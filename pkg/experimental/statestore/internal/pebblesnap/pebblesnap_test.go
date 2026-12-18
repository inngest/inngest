package pebblesnap_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

var (
	errFaultStat    = errors.New("injected vfs stat fault")
	errFaultCreate  = errors.New("injected vfs create fault")
	errFaultOpenRW  = errors.New("injected vfs openrw fault")
	errFaultWrite   = errors.New("injected vfs write fault")
	errFaultSync    = errors.New("injected vfs sync fault")
	errFaultClose   = errors.New("injected vfs close fault")
	errFaultRemove  = errors.New("injected vfs remove fault")
	errFaultSyncDir = errors.New("injected vfs syncdir fault")
)

type faultVFS struct {
	vfs.FS

	matchSuffix string

	statErr     error
	createErr   error
	openRWErr   error
	writeErr    error
	syncErr     error
	closeErr    error
	removeErr   error
	syncDirErrs []error
	syncDirErr  error

	removeCalls  atomic.Int32
	createCalls  atomic.Int32
	openRWCalls  atomic.Int32
	syncDirCalls atomic.Int32
}

func (f *faultVFS) matches(name string) bool {
	if f.matchSuffix == "" {
		return true
	}
	return len(name) >= len(f.matchSuffix) && name[len(name)-len(f.matchSuffix):] == f.matchSuffix
}

func (f *faultVFS) Stat(name string) (vfs.FileInfo, error) {
	if f.statErr != nil && f.matches(name) {
		return nil, f.statErr
	}
	return f.FS.Stat(name)
}

func (f *faultVFS) Create(name string, cat vfs.DiskWriteCategory) (vfs.File, error) {
	if f.matches(name) {
		f.createCalls.Add(1)
		if f.createErr != nil {
			return nil, f.createErr
		}
	}
	inner, err := f.FS.Create(name, cat)
	if err != nil || !f.matches(name) {
		return inner, err
	}
	return &faultVFSFile{File: inner, fs: f}, nil
}

func (f *faultVFS) OpenReadWrite(name string, cat vfs.DiskWriteCategory, opts ...vfs.OpenOption) (vfs.File, error) {
	if f.matches(name) {
		f.openRWCalls.Add(1)
		if f.openRWErr != nil {
			return nil, f.openRWErr
		}
	}
	inner, err := f.FS.OpenReadWrite(name, cat, opts...)
	if err != nil || !f.matches(name) {
		return inner, err
	}
	return &faultVFSFile{File: inner, fs: f}, nil
}

func (f *faultVFS) Remove(name string) error {
	if f.matches(name) {
		f.removeCalls.Add(1)
		if f.removeErr != nil {
			return f.removeErr
		}
	}
	return f.FS.Remove(name)
}

func (f *faultVFS) OpenDir(name string) (vfs.File, error) {
	inner, err := f.FS.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &faultVFSDir{File: inner, fs: f}, nil
}

type faultVFSFile struct {
	vfs.File
	fs *faultVFS
}

func (f *faultVFSFile) Write(p []byte) (int, error) {
	if f.fs.writeErr != nil {
		return 0, f.fs.writeErr
	}
	return f.File.Write(p)
}

func (f *faultVFSFile) Sync() error {
	if f.fs.syncErr != nil {
		return f.fs.syncErr
	}
	return f.File.Sync()
}

func (f *faultVFSFile) Close() error {
	innerErr := f.File.Close()
	if f.fs.closeErr != nil {
		return f.fs.closeErr
	}
	return innerErr
}

type faultVFSDir struct {
	vfs.File
	fs *faultVFS
}

func (d *faultVFSDir) Sync() error {
	d.fs.syncDirCalls.Add(1)
	if len(d.fs.syncDirErrs) > 0 {
		err := d.fs.syncDirErrs[0]
		d.fs.syncDirErrs = d.fs.syncDirErrs[1:]
		if err != nil {
			return err
		}
		return d.File.Sync()
	}
	if d.fs.syncDirErr != nil {
		return d.fs.syncDirErr
	}
	return d.File.Sync()
}

func openTestPebble(t *testing.T, dir string, fs vfs.FS) *pebble.DB {
	t.Helper()
	db, err := pebble.Open(dir, &pebble.Options{
		FS:                 fs,
		DisableWAL:         true,
		FormatMajorVersion: pebble.FormatNewest,
	})
	require.NoError(t, err)
	return db
}

func TestManagerValidationAndPaths(t *testing.T) {
	for _, bad := range []string{"", ".", "/", "///"} {
		_, err := pebblesnap.NewManager(bad, vfs.NewMem())
		require.ErrorIs(t, err, pebblesnap.ErrInvalidArg, "dir=%q", bad)
	}

	m, err := pebblesnap.NewManager("/data/kv///", vfs.NewMem())
	require.NoError(t, err)
	require.Equal(t, "/data/kv", m.Dir())
	require.Equal(t, "/data", m.ParentDir())
	require.Equal(t, "kv", m.BaseName())
	require.Equal(t, "/data/kv.marker", m.MarkerDir())
	require.Equal(t, "/data/kv.marker/"+installmarker.FileName, m.MarkerPath())
	require.Equal(t, "/data/kv.init", m.InitDirPath())
	require.Equal(t, "/data/kv.install", m.InstallDirPath())
	require.Equal(t, "/data/kv.quarantine", m.QuarantineRoot())
	require.NotZero(t, m.SnapshotInstanceID())
	require.True(t, m.IsImmutableFile("000001.sst"))
	require.False(t, m.IsImmutableFile("MANIFEST-000001"))
	require.False(t, m.IsImmutableFile("../000001.sst"))
	require.False(t, m.IsImmutableFile(""))
}

func TestPinAndInstallRoundTripWithChecksumsAndStrictPinIsolation(t *testing.T) {
	srcFS := vfs.NewMem()
	srcMgr, err := pebblesnap.NewManager("/src/db", srcFS)
	require.NoError(t, err)
	srcDB := openTestPebble(t, srcMgr.Dir(), srcFS)
	defer func() { _ = srcDB.Close() }()

	// Write generation 1 and flush to SST.
	require.NoError(t, srcDB.Set([]byte("k1"), []byte("v1-gen1"), pebble.NoSync))
	require.NoError(t, srcDB.Set([]byte("k2"), []byte("v2-gen1"), pebble.NoSync))
	require.NoError(t, srcDB.Flush())

	pin1, files1, unpin1, err := srcMgr.PinWithHandle(func(destDir string) error {
		return srcDB.Checkpoint(destDir)
	})
	require.NoError(t, err)
	require.NotZero(t, pin1)
	require.NotEmpty(t, files1)

	// Mutate source DB after pin1 and create overlapping pin2.
	require.NoError(t, srcDB.Set([]byte("k1"), []byte("v1-gen2"), pebble.NoSync))
	require.NoError(t, srcDB.Set([]byte("k3"), []byte("v3-gen2"), pebble.NoSync))
	require.NoError(t, srcDB.Flush())

	pin2, files2, unpin2, err := srcMgr.PinWithHandle(func(destDir string) error {
		return srcDB.Checkpoint(destDir)
	})
	require.NoError(t, err)
	require.Greater(t, pin2, pin1)
	require.NotEmpty(t, files2)

	// Unknown pinID must fail strictly (no fallback to newest pin).
	var tmp [16]byte
	_, err = srcMgr.ReadChunkForPin(999999, files1[0].Name, 0, tmp[:])
	require.ErrorIs(t, err, pebblesnap.ErrPinNotActive)

	// Invalid filename and negative offset must return ErrInvalidArg.
	_, err = srcMgr.ReadChunkForPin(pin1, "../escape", 0, tmp[:])
	require.ErrorIs(t, err, pebblesnap.ErrInvalidArg)
	_, err = srcMgr.ReadChunkForPin(pin1, files1[0].Name, -1, tmp[:])
	require.ErrorIs(t, err, pebblesnap.ErrInvalidArg)

	// Unknown file in active pin must return ErrFileNotInPin.
	_, err = srcMgr.ReadChunkForPin(pin1, "does-not-exist.sst", 0, tmp[:])
	require.ErrorIs(t, err, pebblesnap.ErrFileNotInPin)

	// Stream pin1 into dstMgr using chunked writes + CRC32C verification at FinalizeFile.
	dstFS := vfs.NewMem()
	dstMgr, err := pebblesnap.NewManager("/dst/db", dstFS)
	require.NoError(t, err)
	instBefore := dstMgr.SnapshotInstanceID()

	require.NoError(t, dstMgr.PrepareInstallStaging())
	instDuring := dstMgr.SnapshotInstanceID()
	require.NotEqual(t, instBefore, instDuring)

	// Include a zero-byte file to verify FinalizeFile creates it with CRC 0.
	require.NoError(t, dstMgr.FinalizeFile("ZERO-BYTE", 0))
	keep := make(map[string]struct{}, len(files1))
	for _, f := range files1 {
		keep[f.Name] = struct{}{}
		buf := make([]byte, 128)
		var off int64
		for off < f.Size {
			n, rErr := srcMgr.ReadChunkForPin(pin1, f.Name, off, buf)
			if n > 0 {
				require.NoError(t, dstMgr.WriteChunk(f.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
			require.NoError(t, rErr)
		}
		require.Equal(t, f.Size, off)
		require.NoError(t, dstMgr.FinalizeFile(f.Name, f.CRC32C))
	}

	// PruneStaging drops extra ZERO-BYTE file while keeping all pin1 files.
	require.NoError(t, dstMgr.PruneStaging(keep))
	_, statErr := dstFS.Stat(dstFS.PathJoin(dstMgr.InstallDirPath(), "ZERO-BYTE"))
	require.True(t, errors.Is(statErr, os.ErrNotExist))

	require.NoError(t, dstMgr.CommitInstall(""))
	instAfter := dstMgr.SnapshotInstanceID()
	require.NotZero(t, instAfter)
	require.NotEqual(t, instDuring, instAfter)

	// Open installed dstDB and verify exact pin1 state (NOT pin2 mutations!).
	dstDB := openTestPebble(t, dstMgr.Dir(), dstFS)
	defer func() { _ = dstDB.Close() }()

	val, closer, err := dstDB.Get([]byte("k1"))
	require.NoError(t, err)
	require.Equal(t, "v1-gen1", string(val))
	require.NoError(t, closer.Close())

	val, closer, err = dstDB.Get([]byte("k2"))
	require.NoError(t, err)
	require.Equal(t, "v2-gen1", string(val))
	require.NoError(t, closer.Close())

	_, _, err = dstDB.Get([]byte("k3"))
	require.ErrorIs(t, err, pebble.ErrNotFound, "dstDB must reflect pin1 cut, not pin2")

	// Unpinning pin1 invalidates pin1 reads while pin2 remains fully readable.
	unpin1()
	unpin1() // idempotent
	_, err = srcMgr.ReadChunkForPin(pin1, files1[0].Name, 0, tmp[:])
	require.ErrorIs(t, err, pebblesnap.ErrPinNotActive)

	n, err := srcMgr.ReadChunkForPin(pin2, files2[0].Name, 0, tmp[:])
	require.True(t, err == nil || errors.Is(err, io.EOF))
	require.GreaterOrEqual(t, n, 0)
	unpin2()

	// Both checkpoint directories must be cleaned up.
	entries, err := srcFS.List("/src")
	require.NoError(t, err)
	for _, e := range entries {
		require.NotContains(t, e, ".ckpt-", "leftover checkpoint dir %s", e)
	}
}

func TestFinalizeFileChecksumMismatchRejectsAndRemovesCorruptFile(t *testing.T) {
	memFS := vfs.NewMem()
	mgr, err := pebblesnap.NewManager("/data/db", memFS)
	require.NoError(t, err)
	require.NoError(t, mgr.PrepareInstallStaging())

	payload := []byte("authentic sst payload bytes")
	goodCRC := crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli))
	corruptPayload := bytes.Clone(payload)
	corruptPayload[5] ^= 0xFF

	require.NoError(t, mgr.WriteChunk("000001.sst", 0, corruptPayload))
	err = mgr.FinalizeFile("000001.sst", goodCRC)
	require.ErrorIs(t, err, pebblesnap.ErrChecksumMismatch)

	// Corrupt staged file must have been removed on mismatch.
	_, statErr := memFS.Stat(memFS.PathJoin(mgr.InstallDirPath(), "000001.sst"))
	require.True(t, errors.Is(statErr, os.ErrNotExist))

	// Rewriting valid bytes with the expected CRC succeeds.
	require.NoError(t, mgr.WriteChunk("000001.sst", 0, payload))
	require.NoError(t, mgr.FinalizeFile("000001.sst", goodCRC))
	require.NoError(t, mgr.AbortInstall())
}

func TestConcurrentPinsAndUnpinDuringActiveRead(t *testing.T) {
	memFS := vfs.NewMem()
	mgr, err := pebblesnap.NewManager("/data/db", memFS)
	require.NoError(t, err)
	db := openTestPebble(t, mgr.Dir(), memFS)
	defer func() { _ = db.Close() }()

	for i := range 20 {
		require.NoError(t, db.Set([]byte(fmt.Sprintf("k%02d", i)), bytes.Repeat([]byte{'a' + byte(i%26)}, 4096), pebble.NoSync))
	}
	require.NoError(t, db.Flush())

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pinID, files, unpin, err := mgr.PinWithHandle(func(destDir string) error {
				return db.Checkpoint(destDir)
			})
			if err != nil {
				errs <- err
				return
			}
			// Read every file and verify CRC32C matches FileInfo.CRC32C while
			// overlapping with sibling goroutines pinning/unpinning.
			tbl := crc32.MakeTable(crc32.Castagnoli)
			for _, f := range files {
				h := crc32.New(tbl)
				buf := make([]byte, 512)
				var off int64
				for off < f.Size {
					n, rErr := mgr.ReadChunkForPin(pinID, f.Name, off, buf)
					if n > 0 {
						_, _ = h.Write(buf[:n])
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
					if rErr != nil {
						unpin()
						errs <- rErr
						return
					}
				}
				if got := h.Sum32(); got != f.CRC32C {
					unpin()
					errs <- fmt.Errorf("worker %d file %s crc got 0x%x want 0x%x", id, f.Name, got, f.CRC32C)
					return
				}
			}
			unpin()
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	require.NoError(t, mgr.Close())
	_, _, _, err = mgr.PinWithHandle(func(destDir string) error { return db.Checkpoint(destDir) })
	require.ErrorIs(t, err, pebblesnap.ErrClosed)
}

func TestVFSInstallMarkerFaultSemantics(t *testing.T) {
	t.Run("write_fail_clean_remove_not_indeterminate", func(t *testing.T) {
		base := vfs.NewMem()
		require.NoError(t, base.MkdirAll("/data", 0o755))
		ffs := &faultVFS{
			FS:          base,
			matchSuffix: "/" + installmarker.FileName,
			writeErr:    errFaultWrite,
		}
		mgr, err := pebblesnap.NewManager("/data/kv", ffs)
		require.NoError(t, err)

		err = mgr.WriteInstallMarker()
		require.ErrorIs(t, err, errFaultWrite)
		require.NotErrorIs(t, err, installmarker.ErrIndeterminate)
		require.Equal(t, int32(1), ffs.removeCalls.Load())

		has, hErr := installmarker.HasVFS(base, mgr.MarkerDir())
		require.NoError(t, hErr)
		require.False(t, has)
	})

	t.Run("write_fail_and_cleanup_remove_fail_is_indeterminate", func(t *testing.T) {
		base := vfs.NewMem()
		require.NoError(t, base.MkdirAll("/data", 0o755))
		ffs := &faultVFS{
			FS:          base,
			matchSuffix: "/" + installmarker.FileName,
			writeErr:    errFaultWrite,
			removeErr:   errFaultRemove,
		}
		mgr, err := pebblesnap.NewManager("/data/kv", ffs)
		require.NoError(t, err)

		err = mgr.WriteInstallMarker()
		require.ErrorIs(t, err, errFaultWrite)
		require.ErrorIs(t, err, errFaultRemove)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
	})

	t.Run("stat_fail_before_write_is_indeterminate", func(t *testing.T) {
		base := vfs.NewMem()
		require.NoError(t, base.MkdirAll("/data", 0o755))
		ffs := &faultVFS{
			FS:          base,
			matchSuffix: "/" + installmarker.FileName,
			statErr:     errFaultStat,
		}
		mgr, err := pebblesnap.NewManager("/data/kv", ffs)
		require.NoError(t, err)

		has, hErr := mgr.HasInstallMarker()
		require.False(t, has)
		require.ErrorIs(t, hErr, errFaultStat)

		err = mgr.WriteInstallMarker()
		require.ErrorIs(t, err, errFaultStat)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
		require.Zero(t, ffs.removeCalls.Load())
	})

	t.Run("preexisting_marker_uses_openrw_and_never_deletes_on_fail", func(t *testing.T) {
		base := vfs.NewMem()
		require.NoError(t, base.MkdirAll("/data", 0o755))
		mgrBase, err := pebblesnap.NewManager("/data/kv", base)
		require.NoError(t, err)
		require.NoError(t, mgrBase.WriteInstallMarker())

		ffs := &faultVFS{
			FS:          base,
			matchSuffix: "/" + installmarker.FileName,
			syncErr:     errFaultSync,
		}
		mgr, err := pebblesnap.NewManager("/data/kv", ffs)
		require.NoError(t, err)

		err = mgr.WriteInstallMarker()
		require.ErrorIs(t, err, errFaultSync)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
		require.Zero(t, ffs.createCalls.Load(), "must open existing marker via OpenReadWrite, never Create")
		require.Equal(t, int32(1), ffs.openRWCalls.Load())
		require.Zero(t, ffs.removeCalls.Load(), "must NEVER delete a pre-existing marker")

		has, hErr := mgrBase.HasInstallMarker()
		require.NoError(t, hErr)
		require.True(t, has)
	})

	t.Run("remove_syncdir_fail_is_indeterminate", func(t *testing.T) {
		base := vfs.NewMem()
		require.NoError(t, base.MkdirAll("/data", 0o755))
		mgrBase, err := pebblesnap.NewManager("/data/kv", base)
		require.NoError(t, err)
		require.NoError(t, mgrBase.WriteInstallMarker())

		ffs := &faultVFS{
			FS:          base,
			matchSuffix: "/" + installmarker.FileName,
			syncDirErr:  errFaultSyncDir,
		}
		mgr, err := pebblesnap.NewManager("/data/kv", ffs)
		require.NoError(t, err)

		err = mgr.RemoveInstallMarker()
		require.ErrorIs(t, err, errFaultSyncDir)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
	})

	t.Run("create_fail_not_indeterminate", func(t *testing.T) {
		base := vfs.NewMem()
		require.NoError(t, base.MkdirAll("/data", 0o755))
		ffs := &faultVFS{
			FS:          base,
			matchSuffix: "/" + installmarker.FileName,
			createErr:   errFaultCreate,
		}
		mgr, err := pebblesnap.NewManager("/data/kv", ffs)
		require.NoError(t, err)

		err = mgr.WriteInstallMarker()
		require.ErrorIs(t, err, errFaultCreate)
		require.NotErrorIs(t, err, installmarker.ErrIndeterminate)
	})

	t.Run("preexisting_openrw_fail_is_indeterminate", func(t *testing.T) {
		base := vfs.NewMem()
		require.NoError(t, base.MkdirAll("/data", 0o755))
		mgrBase, err := pebblesnap.NewManager("/data/kv", base)
		require.NoError(t, err)
		require.NoError(t, mgrBase.WriteInstallMarker())

		ffs := &faultVFS{
			FS:          base,
			matchSuffix: "/" + installmarker.FileName,
			openRWErr:   errFaultOpenRW,
		}
		mgr, err := pebblesnap.NewManager("/data/kv", ffs)
		require.NoError(t, err)

		err = mgr.WriteInstallMarker()
		require.ErrorIs(t, err, errFaultOpenRW)
		require.ErrorIs(t, err, installmarker.ErrIndeterminate)
		require.Zero(t, ffs.removeCalls.Load())
	})

	t.Run("close_fail_clean_remove_not_indeterminate", func(t *testing.T) {
		base := vfs.NewMem()
		require.NoError(t, base.MkdirAll("/data", 0o755))
		ffs := &faultVFS{
			FS:          base,
			matchSuffix: "/" + installmarker.FileName,
			closeErr:    errFaultClose,
		}
		mgr, err := pebblesnap.NewManager("/data/kv", ffs)
		require.NoError(t, err)

		err = mgr.WriteInstallMarker()
		require.ErrorIs(t, err, errFaultClose)
		require.NotErrorIs(t, err, installmarker.ErrIndeterminate)
		require.Equal(t, int32(1), ffs.removeCalls.Load())
	})

	t.Run("remove_missing_marker_when_parent_missing_is_idempotent", func(t *testing.T) {
		base := vfs.NewMem()
		mgr, err := pebblesnap.NewManager("/fresh/kv", base)
		require.NoError(t, err)
		require.NoError(t, mgr.RemoveInstallMarker())
	})
}

func TestQuarantineRotatesInstanceIDAndPreservesEntries(t *testing.T) {
	memFS := vfs.NewMem()
	mgr, err := pebblesnap.NewManager("/data/db", memFS)
	require.NoError(t, err)
	db := openTestPebble(t, mgr.Dir(), memFS)
	require.NoError(t, db.Set([]byte("k"), []byte("v"), pebble.NoSync))
	require.NoError(t, db.Flush())
	require.NoError(t, db.Close())

	inst1 := mgr.SnapshotInstanceID()
	ts := time.Unix(1_700_000_000, 0)
	require.NoError(t, mgr.Quarantine("", 10, ts, slog.LevelInfo))
	inst2 := mgr.SnapshotInstanceID()
	require.NotEqual(t, inst1, inst2)

	hasData, err := mgr.HasLocalData()
	require.NoError(t, err)
	require.False(t, hasData)

	entries, err := memFS.List(mgr.QuarantineRoot())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "db-10-1700000000", entries[0])

	// Second quarantine with identical (lsn, ts) gets collision suffix -1.
	db2 := openTestPebble(t, mgr.Dir(), memFS)
	require.NoError(t, db2.Close())
	require.NoError(t, mgr.Quarantine("", 10, ts, slog.LevelInfo))
	entries, err = memFS.List(mgr.QuarantineRoot())
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestEnsureInitializedAndCrashRecoveryOfLeftoverDirs(t *testing.T) {
	memFS := vfs.NewMem()
	mgr, err := pebblesnap.NewManager("/data/db", memFS)
	require.NoError(t, err)

	// Simulate crashed leftover .init and .ckpt-99 directories.
	require.NoError(t, memFS.MkdirAll(mgr.InitDirPath(), 0o755))
	require.NoError(t, memFS.MkdirAll(mgr.Dir()+".ckpt-99", 0o755))

	initCalls := 0
	require.NoError(t, mgr.EnsureInitialized(func(initDir string) error {
		initCalls++
		db := openTestPebble(t, initDir, memFS)
		return db.Close()
	}))
	require.Equal(t, 1, initCalls)

	hasData, err := mgr.HasLocalData()
	require.NoError(t, err)
	require.True(t, hasData)

	// Leftover .init and .ckpt-99 must be gone.
	_, err = memFS.Stat(mgr.InitDirPath())
	require.True(t, errors.Is(err, os.ErrNotExist))
	_, err = memFS.Stat(mgr.Dir() + ".ckpt-99")
	require.True(t, errors.Is(err, os.ErrNotExist))

	// Calling EnsureInitialized on non-empty DB must not re-initialize or wipe.
	require.NoError(t, mgr.EnsureInitialized(func(initDir string) error {
		initCalls++
		return errors.New("must not re-init existing DB")
	}))
	require.Equal(t, 1, initCalls)
}

func TestFinalizeFileRejectsZeroChecksumOnNonEmptyFileAndSyncsDirOnMismatch(t *testing.T) {
	base := vfs.NewMem()
	ffs := &faultVFS{FS: base}
	mgr, err := pebblesnap.NewManager("/data/db", ffs)
	require.NoError(t, err)
	require.NoError(t, mgr.PrepareInstallStaging())

	// Non-empty file with expectedCRC32C == 0 MUST be rejected (never skipped!),
	// deleted from staging, and the staging directory MUST be synced after removal.
	payload := []byte("non-empty payload must never bypass crc with 0")
	require.NoError(t, mgr.WriteChunk("000001.sst", 0, payload))

	syncsBefore := ffs.syncDirCalls.Load()
	err = mgr.FinalizeFile("000001.sst", 0)
	require.ErrorIs(t, err, pebblesnap.ErrChecksumMismatch)
	require.Greater(t, ffs.syncDirCalls.Load(), syncsBefore, "SyncDir must run after deleting corrupt staged file")

	_, statErr := base.Stat(base.PathJoin(mgr.InstallDirPath(), "000001.sst"))
	require.True(t, errors.Is(statErr, os.ErrNotExist), "corrupt staged file must be removed")

	// Zero-byte file with expectedCRC32C == 0 MUST still succeed (crc32(nil) == 0).
	require.NoError(t, mgr.FinalizeFile("EMPTY", 0))
	info, statErr := base.Stat(base.PathJoin(mgr.InstallDirPath(), "EMPTY"))
	require.NoError(t, statErr)
	require.Zero(t, info.Size())

	// Non-empty file with its true Castagnoli CRC32C succeeds.
	goodCRC := crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli))
	require.NoError(t, mgr.WriteChunk("000001.sst", 0, payload))
	require.NoError(t, mgr.FinalizeFile("000001.sst", goodCRC))
	require.NoError(t, mgr.AbortInstall())
}

func TestPinWithHandleVsConcurrentCleanupLeftoverCheckpoints(t *testing.T) {
	memFS := vfs.NewMem()
	mgr, err := pebblesnap.NewManager("/data/db", memFS)
	require.NoError(t, err)
	db := openTestPebble(t, mgr.Dir(), memFS)
	defer func() { _ = db.Close() }()

	require.NoError(t, db.Set([]byte("k1"), []byte("v1"), pebble.NoSync))
	require.NoError(t, db.Flush())

	// Seed a genuinely stale leftover checkpoint dir alongside the DB.
	staleDir := mgr.Dir() + ".ckpt-999"
	require.NoError(t, memFS.MkdirAll(staleDir, 0o755))

	enteredCkpt := make(chan string, 1)
	releaseCkpt := make(chan struct{})
	type pinRes struct {
		id    uint64
		files []pebblesnap.FileInfo
		unpin func()
		err   error
	}
	resCh := make(chan pinRes, 1)
	go func() {
		id, files, unpin, pErr := mgr.PinWithHandle(func(destDir string) error {
			if err := db.Checkpoint(destDir); err != nil {
				return err
			}
			enteredCkpt <- destDir
			<-releaseCkpt
			return nil
		})
		resCh <- pinRes{id: id, files: files, unpin: unpin, err: pErr}
	}()

	inProgressDir := <-enteredCkpt

	// Run CleanupLeftoverCheckpoints WHILE PinWithHandle has created destDir
	// but has NOT yet promoted pinID to pinsByID.
	require.NoError(t, mgr.CleanupLeftoverCheckpoints())

	// Stale leftover dir MUST be cleaned up, while in-progress pin dir MUST survive!
	_, err = memFS.Stat(staleDir)
	require.True(t, errors.Is(err, os.ErrNotExist), "stale leftover checkpoint must be deleted")
	_, err = memFS.Stat(inProgressDir)
	require.NoError(t, err, "in-progress PinWithHandle checkpoint dir must be protected from cleanup")

	close(releaseCkpt)
	res := <-resCh
	require.NoError(t, res.err)
	require.NotEmpty(t, res.files)

	// Reading every pinned file must succeed with matching CRC32C.
	tbl := crc32.MakeTable(crc32.Castagnoli)
	for _, f := range res.files {
		buf := make([]byte, f.Size)
		if f.Size > 0 {
			n, rErr := mgr.ReadChunkForPin(res.id, f.Name, 0, buf)
			require.True(t, rErr == nil || errors.Is(rErr, io.EOF))
			require.Equal(t, int(f.Size), n)
		}
		require.Equal(t, f.CRC32C, crc32.Checksum(buf, tbl))
	}

	res.unpin()
	_, err = memFS.Stat(inProgressDir)
	require.True(t, errors.Is(err, os.ErrNotExist))
}

type hookVFS struct {
	vfs.FS
	onRename    func(oldname, newname string)
	onRemoveAll func(name string)
	onReadAt    func(name string)
	onWriteAt   func(name string)
}

func (h *hookVFS) Rename(oldname, newname string) error {
	if h.onRename != nil {
		h.onRename(oldname, newname)
	}
	return h.FS.Rename(oldname, newname)
}

func (h *hookVFS) RemoveAll(name string) error {
	if h.onRemoveAll != nil {
		h.onRemoveAll(name)
	}
	return h.FS.RemoveAll(name)
}

func (h *hookVFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	f, err := h.FS.Open(name, opts...)
	if err != nil {
		return nil, err
	}
	return &hookVFSFile{File: f, name: name, h: h}, nil
}

func (h *hookVFS) OpenReadWrite(name string, cat vfs.DiskWriteCategory, opts ...vfs.OpenOption) (vfs.File, error) {
	f, err := h.FS.OpenReadWrite(name, cat, opts...)
	if err != nil {
		return nil, err
	}
	return &hookVFSFile{File: f, name: name, h: h}, nil
}

type hookVFSFile struct {
	vfs.File
	name string
	h    *hookVFS
}

func (f *hookVFSFile) ReadAt(p []byte, off int64) (int, error) {
	if f.h.onReadAt != nil {
		f.h.onReadAt(f.name)
	}
	return f.File.ReadAt(p, off)
}

func (f *hookVFSFile) WriteAt(p []byte, off int64) (int, error) {
	if f.h.onWriteAt != nil {
		f.h.onWriteAt(f.name)
	}
	return f.File.WriteAt(p, off)
}

func TestCommitInstallBlocksConcurrentWriteChunkAndMutators(t *testing.T) {
	base := vfs.NewMem()
	enteredRename := make(chan struct{})
	releaseRename := make(chan struct{})
	var renameOnce sync.Once
	hfs := &hookVFS{
		FS: base,
		onRename: func(oldname, newname string) {
			renameOnce.Do(func() {
				close(enteredRename)
				<-releaseRename
			})
		},
	}

	mgr, err := pebblesnap.NewManager("/data/db", hfs)
	require.NoError(t, err)
	require.NoError(t, mgr.PrepareInstallStaging())

	payload := []byte("valid-file")
	crc := crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli))
	require.NoError(t, mgr.WriteChunk("000001.sst", 0, payload))
	require.NoError(t, mgr.FinalizeFile("000001.sst", crc))

	commitDone := make(chan error, 1)
	go func() {
		commitDone <- mgr.CommitInstall("")
	}()

	select {
	case <-enteredRename:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CommitInstall to reach Rename")
	}

	// While CommitInstall is mid-Rename, installDraining MUST remain true so
	// concurrent WriteChunk, FinalizeFile, and PruneStaging all fail immediately.
	require.ErrorIs(t, mgr.WriteChunk("intruder.sst", 0, []byte("bad")), pebblesnap.ErrInstallNotActive)
	require.ErrorIs(t, mgr.FinalizeFile("intruder.sst", 0), pebblesnap.ErrInstallNotActive)
	require.ErrorIs(t, mgr.PruneStaging(nil), pebblesnap.ErrInstallNotActive)

	close(releaseRename)
	require.NoError(t, <-commitDone)

	// Target dir must contain only the committed file, never the intruder.
	entries, err := base.List(mgr.Dir())
	require.NoError(t, err)
	require.Equal(t, []string{"000001.sst"}, entries)
}

func TestCloseWaitsForActiveReadChunkForPinAndDeferredRemoveAll(t *testing.T) {
	base := vfs.NewMem()
	enteredRead := make(chan struct{})
	releaseRead := make(chan struct{})
	var readOnce sync.Once
	var armReadPause atomic.Bool
	var closedReturned atomic.Bool
	var removeAfterClose atomic.Bool
	var removedCkpt atomic.Bool

	hfs := &hookVFS{
		FS: base,
		onReadAt: func(name string) {
			if armReadPause.Load() && bytes.Contains([]byte(name), []byte(".ckpt-")) {
				readOnce.Do(func() {
					close(enteredRead)
					<-releaseRead
				})
			}
		},
		onRemoveAll: func(name string) {
			if bytes.Contains([]byte(name), []byte(".ckpt-")) {
				removedCkpt.Store(true)
				if closedReturned.Load() {
					removeAfterClose.Store(true)
				}
			}
		},
	}

	mgr, err := pebblesnap.NewManager("/data/db", hfs)
	require.NoError(t, err)
	db := openTestPebble(t, mgr.Dir(), base)
	defer func() { _ = db.Close() }()
	require.NoError(t, db.Set([]byte("k1"), []byte("val1"), pebble.NoSync))
	require.NoError(t, db.Flush())

	pinID, files, unpin, err := mgr.PinWithHandle(func(destDir string) error {
		return db.Checkpoint(destDir)
	})
	require.NoError(t, err)
	var target pebblesnap.FileInfo
	for _, f := range files {
		if f.Size > 0 {
			target = f
			break
		}
	}
	require.NotZero(t, target.Size)
	armReadPause.Store(true)

	readDone := make(chan error, 1)
	go func() {
		buf := make([]byte, target.Size)
		_, rErr := mgr.ReadChunkForPin(pinID, target.Name, 0, buf)
		if errors.Is(rErr, io.EOF) {
			rErr = nil
		}
		readDone <- rErr
	}()

	select {
	case <-enteredRead:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReadChunkForPin to enter ReadAt")
	}

	// Unpin while ReadChunkForPin is active so RemoveAll is deferred to the reader.
	unpin()

	closeDone := make(chan error, 1)
	go func() {
		err := mgr.Close()
		closedReturned.Store(true)
		closeDone <- err
	}()

	// Close MUST wait while ReadChunkForPin is active.
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned prematurely while ReadChunkForPin was active (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseRead)
	require.NoError(t, <-readDone)
	require.NoError(t, <-closeDone)

	require.True(t, removedCkpt.Load(), "deferred checkpoint directory RemoveAll must have run")
	require.False(t, removeAfterClose.Load(), "deferred RemoveAll must complete strictly BEFORE Close() returns")
}

func TestWipeLocalDrainsActiveInstallIOAndRotatesInstanceID(t *testing.T) {
	base := vfs.NewMem()
	enteredWrite := make(chan struct{})
	releaseWrite := make(chan struct{})
	var writeOnce sync.Once
	hfs := &hookVFS{
		FS: base,
		onWriteAt: func(name string) {
			writeOnce.Do(func() {
				close(enteredWrite)
				<-releaseWrite
			})
		},
	}

	mgr, err := pebblesnap.NewManager("/data/db", hfs)
	require.NoError(t, err)
	require.NoError(t, mgr.PrepareInstallStaging())
	instBefore := mgr.SnapshotInstanceID()

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- mgr.WriteChunk("000001.sst", 0, []byte("in-flight-write"))
	}()

	select {
	case <-enteredWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WriteChunk to enter WriteAt")
	}

	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- mgr.WipeLocal()
	}()

	// WipeLocal MUST wait for the active WriteChunk to finish before wiping.
	select {
	case err := <-wipeDone:
		t.Fatalf("WipeLocal returned prematurely while WriteChunk was active (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseWrite)
	require.NoError(t, <-writeDone)
	require.NoError(t, <-wipeDone)

	require.NotEqual(t, instBefore, mgr.SnapshotInstanceID(), "WipeLocal must rotate SnapshotInstanceID")
	require.ErrorIs(t, mgr.WriteChunk("after.sst", 0, []byte("x")), pebblesnap.ErrInstallNotActive)
	_, statErr := base.Stat(mgr.InstallDirPath())
	require.True(t, errors.Is(statErr, os.ErrNotExist))
}

func TestBeginFinishPinOffLockAndAbortPendingPin(t *testing.T) {
	base := vfs.NewMem()
	var (
		readAtCalls   atomic.Int32
		armPause      atomic.Bool
		enteredHash   = make(chan struct{})
		releaseHash   = make(chan struct{})
		pauseOnce     sync.Once
	)
	hfs := &hookVFS{
		FS: base,
		onReadAt: func(name string) {
			if bytes.Contains([]byte(name), []byte(".ckpt-")) {
				readAtCalls.Add(1)
				if armPause.Load() {
					pauseOnce.Do(func() {
						close(enteredHash)
						<-releaseHash
					})
				}
			}
		},
	}

	mgr, err := pebblesnap.NewManager("/data/db", hfs)
	require.NoError(t, err)
	db := openTestPebble(t, mgr.Dir(), base)
	defer func() { _ = db.Close() }()

	require.NoError(t, db.Set([]byte("k1"), bytes.Repeat([]byte("a"), 8192), pebble.NoSync))
	require.NoError(t, db.Flush())

	// Simulate an engine lock held ONLY during BeginPin and released before FinishPin.
	var engineMu sync.Mutex
	engineMu.Lock()
	pinID, err := mgr.BeginPin(func(destDir string) error {
		return db.Checkpoint(destDir)
	})
	engineMu.Unlock()
	require.NoError(t, err)
	require.Zero(t, readAtCalls.Load(), "BeginPin must perform zero file reads/CRC32C checksumming")

	// CleanupLeftoverCheckpoints must protect the pending pin before FinishPin.
	require.NoError(t, mgr.CleanupLeftoverCheckpoints())

	armPause.Store(true)
	type finishRes struct {
		files []pebblesnap.FileInfo
		unpin func()
		err   error
	}
	resCh := make(chan finishRes, 1)
	go func() {
		files, unpin, fErr := mgr.FinishPin(pinID)
		resCh <- finishRes{files: files, unpin: unpin, err: fErr}
	}()

	select {
	case <-enteredHash:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for FinishPin to enter ReadAt")
	}

	// While FinishPin is blocked checksumming files, foreground DB writes under
	// engineMu AND CleanupLeftoverCheckpoints MUST NOT block!
	fgDone := make(chan error, 1)
	go func() {
		engineMu.Lock()
		defer engineMu.Unlock()
		if err := db.Set([]byte("fg-concurrent"), []byte("ok"), pebble.NoSync); err != nil {
			fgDone <- err
			return
		}
		if err := db.Flush(); err != nil {
			fgDone <- err
			return
		}
		fgDone <- mgr.CleanupLeftoverCheckpoints()
	}()
	select {
	case err := <-fgDone:
		require.NoError(t, err)
	case <-time.After(1 * time.Second):
		close(releaseHash)
		t.Fatal("foreground writes/cleanup blocked while FinishPin was checksumming off-lock")
	}

	close(releaseHash)
	res := <-resCh
	require.NoError(t, res.err)
	require.NotEmpty(t, res.files)
	require.Greater(t, readAtCalls.Load(), int32(0))
	res.unpin()

	// AbortPendingPin cleans up an unfinished pin cleanly.
	armPause.Store(false)
	abortPinID, err := mgr.BeginPin(func(destDir string) error {
		return db.Checkpoint(destDir)
	})
	require.NoError(t, err)
	abortDir := fmt.Sprintf("%s.ckpt-%d", mgr.Dir(), abortPinID)
	_, err = base.Stat(abortDir)
	require.NoError(t, err)

	mgr.AbortPendingPin(abortPinID)
	mgr.AbortPendingPin(abortPinID) // idempotent
	_, err = base.Stat(abortDir)
	require.True(t, errors.Is(err, os.ErrNotExist))

	_, _, err = mgr.FinishPin(abortPinID)
	require.ErrorIs(t, err, pebblesnap.ErrPinNotActive)
}

func TestWriteChunkAfterFinalizeAndCommitRejectsUnfinalizedFiles(t *testing.T) {
	memFS := vfs.NewMem()
	mgr, err := pebblesnap.NewManager("/data/db", memFS)
	require.NoError(t, err)
	require.NoError(t, mgr.PrepareInstallStaging())

	payload := []byte("verified-sst-bytes")
	crc := crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli))
	require.NoError(t, mgr.WriteChunk("000001.sst", 0, payload))
	require.NoError(t, mgr.FinalizeFile("000001.sst", crc))

	// WriteChunk to an already-finalized file MUST be rejected.
	err = mgr.WriteChunk("000001.sst", 0, []byte("tampered"))
	require.ErrorIs(t, err, pebblesnap.ErrFileAlreadyFinalized)

	// Stage a second file without calling FinalizeFile on it.
	require.NoError(t, mgr.WriteChunk("000002.sst", 0, []byte("unverified")))

	// CommitInstall MUST reject and prune the unfinalized file without touching targetDir.
	err = mgr.CommitInstall("")
	require.ErrorIs(t, err, pebblesnap.ErrUnfinalizedFile)

	// Target dir must NOT exist yet, and the unfinalized file must have been pruned from staging.
	_, statErr := memFS.Stat(mgr.Dir())
	require.True(t, errors.Is(statErr, os.ErrNotExist))
	_, statErr = memFS.Stat(memFS.PathJoin(mgr.InstallDirPath(), "000002.sst"))
	require.True(t, errors.Is(statErr, os.ErrNotExist))

	// Now that only finalized files remain in staging, CommitInstall succeeds!
	require.NoError(t, mgr.CommitInstall(""))
	entries, err := memFS.List(mgr.Dir())
	require.NoError(t, err)
	require.Equal(t, []string{"000001.sst"}, entries)
}

func TestFinalizeFileChecksumMismatchSurfacesRemoveAndSyncDirErrors(t *testing.T) {
	base := vfs.NewMem()
	ffs := &faultVFS{
		FS:          base,
		matchSuffix: "000001.sst",
	}
	mgr, err := pebblesnap.NewManager("/data/db", ffs)
	require.NoError(t, err)
	require.NoError(t, mgr.PrepareInstallStaging())

	require.NoError(t, mgr.WriteChunk("000001.sst", 0, []byte("corrupt-data")))
	ffs.removeErr = errFaultRemove
	ffs.syncDirErr = errFaultSyncDir
	err = mgr.FinalizeFile("000001.sst", 0xDEADBEEF)
	require.ErrorIs(t, err, pebblesnap.ErrChecksumMismatch)
	require.ErrorIs(t, err, errFaultRemove)
	require.ErrorIs(t, err, errFaultSyncDir)
}

type quarRemoveErrVFS struct {
	vfs.FS
	matchSubstr string
	removeErr   error
	fakeSizeSub string
	fakeSize2   string
	calls       atomic.Int32
}

type fakeSizeFI struct {
	vfs.FileInfo
	sz int64
}

func (f fakeSizeFI) Size() int64 { return f.sz }

func (q *quarRemoveErrVFS) Stat(name string) (vfs.FileInfo, error) {
	fi, err := q.FS.Stat(name)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() && (bytes.Contains([]byte(name), []byte(q.fakeSizeSub)) || bytes.Contains([]byte(name), []byte(q.fakeSize2))) {
		return fakeSizeFI{FileInfo: fi, sz: sys.QuarantineMaxBytes}, nil
	}
	return fi, nil
}

func (q *quarRemoveErrVFS) RemoveAll(name string) error {
	if q.matchSubstr != "" && bytes.Contains([]byte(name), []byte(q.matchSubstr)) {
		q.calls.Add(1)
		return q.removeErr
	}
	return q.FS.RemoveAll(name)
}

func TestQuarantineSkipsUnremovableOldEntryAndPrunesOlderEntries(t *testing.T) {
	base := vfs.NewMem()
	require.NoError(t, base.MkdirAll("/data/db.quarantine/db-1-100", 0o755))
	f1, err := base.Create("/data/db.quarantine/db-1-100/f1", vfs.WriteCategoryUnspecified)
	require.NoError(t, err)
	_, _ = f1.Write([]byte("1"))
	require.NoError(t, f1.Close())

	require.NoError(t, base.MkdirAll("/data/db.quarantine/db-2-200", 0o755))
	f2, err := base.Create("/data/db.quarantine/db-2-200/f2", vfs.WriteCategoryUnspecified)
	require.NoError(t, err)
	_, _ = f2.Write([]byte("2"))
	require.NoError(t, f2.Close())

	db := openTestPebble(t, "/data/db", base)
	require.NoError(t, db.Close())

	qfs := &quarRemoveErrVFS{
		FS:          base,
		matchSubstr: "db-2-200",
		removeErr:   os.ErrPermission,
		fakeSizeSub: "db-1-100",
		fakeSize2:   "db-2-200",
	}
	mgr, err := pebblesnap.NewManager("/data/db", qfs)
	require.NoError(t, err)

	require.NoError(t, mgr.Quarantine("", 3, time.Unix(1_700_000_300, 0), slog.LevelWarn))
	require.Equal(t, int32(1), qfs.calls.Load())
	_, err = base.Stat("/data/db.quarantine/db-1-100")
	require.True(t, errors.Is(err, os.ErrNotExist), "older entry must still be pruned after EACCES on newer entry")
}

func TestFinishPinContextCancelCleansUpCheckpoint(t *testing.T) {
	base := vfs.NewMem()
	var (
		armPause    atomic.Bool
		enteredRead = make(chan struct{})
		releaseRead = make(chan struct{})
		pauseOnce   sync.Once
	)
	hfs := &hookVFS{
		FS: base,
		onReadAt: func(name string) {
			if armPause.Load() && bytes.Contains([]byte(name), []byte(".ckpt-")) {
				pauseOnce.Do(func() {
					close(enteredRead)
					<-releaseRead
				})
			}
		},
	}

	mgr, err := pebblesnap.NewManager("/data/db", hfs)
	require.NoError(t, err)
	db := openTestPebble(t, mgr.Dir(), base)
	defer func() { _ = db.Close() }()

	// Write enough data across flushes so multiple files / read chunks are scanned.
	require.NoError(t, db.Set([]byte("k1"), bytes.Repeat([]byte("a"), 128<<10), pebble.NoSync))
	require.NoError(t, db.Flush())
	require.NoError(t, db.Set([]byte("k2"), bytes.Repeat([]byte("b"), 128<<10), pebble.NoSync))
	require.NoError(t, db.Flush())

	// Case 1: pre-canceled context cleans up checkpoint directory immediately.
	pinID1, err := mgr.BeginPin(func(destDir string) error {
		return db.Checkpoint(destDir)
	})
	require.NoError(t, err)
	ckptDir1 := fmt.Sprintf("%s.ckpt-%d", mgr.Dir(), pinID1)
	_, err = base.Stat(ckptDir1)
	require.NoError(t, err)

	preCanceled, preCancel := context.WithCancel(context.Background())
	preCancel()
	files, unpin, err := mgr.FinishPinContext(preCanceled, pinID1)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, files)
	require.Nil(t, unpin)
	_, err = base.Stat(ckptDir1)
	require.True(t, errors.Is(err, os.ErrNotExist), "pre-canceled FinishPinContext must remove checkpoint directory")

	// Case 2: cancellation mid-checksum unblocks cleanly and removes checkpoint directory.
	pinID2, err := mgr.BeginPin(func(destDir string) error {
		return db.Checkpoint(destDir)
	})
	require.NoError(t, err)
	ckptDir2 := fmt.Sprintf("%s.ckpt-%d", mgr.Dir(), pinID2)
	_, err = base.Stat(ckptDir2)
	require.NoError(t, err)

	armPause.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	type finishRes struct {
		files []pebblesnap.FileInfo
		unpin func()
		err   error
	}
	resCh := make(chan finishRes, 1)
	go func() {
		f, u, fErr := mgr.FinishPinContext(ctx, pinID2)
		resCh <- finishRes{files: f, unpin: u, err: fErr}
	}()

	select {
	case <-enteredRead:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for FinishPinContext to begin checksumming")
	}

	cancel()
	close(releaseRead)

	select {
	case res := <-resCh:
		require.ErrorIs(t, res.err, context.Canceled)
		require.Nil(t, res.files)
		require.Nil(t, res.unpin)
	case <-time.After(2 * time.Second):
		t.Fatal("FinishPinContext did not unblock after cancellation")
	}

	_, err = base.Stat(ckptDir2)
	require.True(t, errors.Is(err, os.ErrNotExist), "canceled FinishPinContext must remove checkpoint directory")

	// Nil context must not panic and must report ErrPinNotActive for cleaned-up pin.
	_, _, err = mgr.FinishPinContext(nil, pinID2) //nolint:staticcheck // intentional nil-context guard check
	require.ErrorIs(t, err, pebblesnap.ErrPinNotActive)

	// Close must not block on leaked activePinReads.
	closeDone := make(chan struct{})
	go func() {
		mgr.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("mgr.Close blocked after canceled FinishPinContext")
	}
}

func TestFinishPinCachesImmutableSSTCRCsAndInvalidates(t *testing.T) {
	base := vfs.NewMem()
	var (
		sstReads     atomic.Int32
		mutableReads atomic.Int32
	)
	hfs := &hookVFS{
		FS: base,
		onReadAt: func(name string) {
			if !strings.Contains(name, ".ckpt-") {
				return
			}
			baseName := base.PathBase(name)
			if pebblesnap.IsImmutableFile(baseName) {
				sstReads.Add(1)
			} else {
				mutableReads.Add(1)
			}
		},
	}

	mgr, err := pebblesnap.NewManager("/data/db", hfs)
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	db := openTestPebble(t, mgr.Dir(), base)
	require.NoError(t, db.Set([]byte("k1"), bytes.Repeat([]byte("a"), 16<<10), pebble.NoSync))
	require.NoError(t, db.Flush())
	require.NoError(t, db.Set([]byte("k2"), bytes.Repeat([]byte("b"), 16<<10), pebble.NoSync))
	require.NoError(t, db.Flush())

	// 1. First FinishPin hashes both immutable .sst files and mutable metadata files.
	_, files1, unpin1, err := mgr.PinWithHandle(func(destDir string) error {
		return db.Checkpoint(destDir)
	})
	require.NoError(t, err)
	defer unpin1()
	require.NotEmpty(t, files1)
	require.Greater(t, sstReads.Load(), int32(0), "first FinishPin must hash .sst files")
	require.Greater(t, mutableReads.Load(), int32(0), "first FinishPin must hash mutable files")

	// 2. Second FinishPin skips ReadAt on unchanged .sst files, still hashes mutable files,
	//    and returns identical checksums.
	sstReads.Store(0)
	mutableReads.Store(0)
	_, files2, unpin2, err := mgr.PinWithHandle(func(destDir string) error {
		return db.Checkpoint(destDir)
	})
	require.NoError(t, err)
	defer unpin2()
	require.Zero(t, sstReads.Load(), "second FinishPin must not ReadAt unchanged .sst files")
	require.Greater(t, mutableReads.Load(), int32(0), "second FinishPin must still hash mutable files")
	require.Equal(t, files1, files2)

	// 3. RotateInstanceID invalidates the SST CRC cache.
	mgr.RotateInstanceID()
	sstReads.Store(0)
	mutableReads.Store(0)
	_, files3, unpin3, err := mgr.PinWithHandle(func(destDir string) error {
		return db.Checkpoint(destDir)
	})
	require.NoError(t, err)
	defer unpin3()
	require.Greater(t, sstReads.Load(), int32(0), "RotateInstanceID must invalidate cached SST CRCs")
	require.Equal(t, files1, files3)
	require.NoError(t, db.Close())

	// Helper to create synthetic checkpoint files directly on baseFS.
	writeSynthCkpt := func(entries map[string][]byte) func(string) error {
		return func(destDir string) error {
			if err := base.MkdirAll(destDir, 0o755); err != nil {
				return err
			}
			for name, data := range entries {
				f, err := base.Create(base.PathJoin(destDir, name), vfs.WriteCategoryUnspecified)
				if err != nil {
					return err
				}
				if len(data) > 0 {
					// Clone data because Pebble's vfs.NewMem mutates the Write
					// buffer in place when invariants (-race) are enabled.
					if _, err := f.Write(bytes.Clone(data)); err != nil {
						_ = f.Close()
						return err
					}
				}
				if err := f.Close(); err != nil {
					return err
				}
			}
			return nil
		}
	}
	tbl := crc32.MakeTable(crc32.Castagnoli)

	// 4. WipeLocal invalidates cached SST CRCs even if same filename & size reappear.
	payloadA := []byte("aaaa-same-size-payload")
	payloadB := []byte("bbbb-same-size-payload")
	require.Len(t, payloadB, len(payloadA))

	_, fW1, uW1, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst":      payloadA,
		"MANIFEST-000001": []byte("m1"),
	}))
	require.NoError(t, err)
	uW1()
	require.Equal(t, crc32.Checksum(payloadA, tbl), fW1[0].CRC32C, "fW1=%+v", fW1)

	require.NoError(t, mgr.WipeLocal())
	sstReads.Store(0)
	_, fW2, uW2, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst":      payloadB,
		"MANIFEST-000001": []byte("m2"),
	}))
	require.NoError(t, err)
	uW2()
	require.Greater(t, sstReads.Load(), int32(0), "WipeLocal must invalidate cached SST CRCs")
	require.Equal(t, crc32.Checksum(payloadB, tbl), fW2[0].CRC32C)

	// 5. CommitInstall invalidates cached SST CRCs even if same filename & size reappear.
	require.NoError(t, mgr.PrepareInstallStaging())
	require.NoError(t, mgr.WriteChunk("000001.sst", 0, payloadA))
	require.NoError(t, mgr.FinalizeFile("000001.sst", crc32.Checksum(payloadA, tbl)))
	require.NoError(t, mgr.CommitInstall(""))

	sstReads.Store(0)
	_, fC1, uC1, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadA,
	}))
	require.NoError(t, err)
	uC1()
	require.Greater(t, sstReads.Load(), int32(0), "CommitInstall must invalidate cached SST CRCs")
	require.Equal(t, crc32.Checksum(payloadA, tbl), fC1[0].CRC32C)

	// 6. Pruning compacted SSTs: after a pin without 000001.sst finishes with no pending pins,
	//    000001.sst is pruned from the cache while 000002.sst stays cached.
	payload2 := []byte("second-sst-payload")
	_, _, uP1, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadA,
		"000002.sst": payload2,
	}))
	require.NoError(t, err)
	uP1()

	sstReads.Store(0)
	_, fP2, uP2, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000002.sst": payload2,
	}))
	require.NoError(t, err)
	uP2()
	require.Zero(t, sstReads.Load(), "000002.sst must hit cache")
	require.Equal(t, crc32.Checksum(payload2, tbl), fP2[0].CRC32C)

	// Re-presenting 000001.sst must miss cache because it was pruned when compacted away.
	sstReads.Store(0)
	_, fP3, uP3, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadA,
		"000002.sst": payload2,
	}))
	require.NoError(t, err)
	uP3()
	require.Greater(t, sstReads.Load(), int32(0), "pruned compacted SST 000001.sst must be re-hashed if re-presented")
	require.Equal(t, crc32.Checksum(payloadA, tbl), fP3[0].CRC32C)

	// 7. Size change on an SST name misses cache and updates the cached CRC.
	payloadLonger := []byte("aaaa-same-size-payload-extended")
	sstReads.Store(0)
	_, fS1, uS1, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadLonger,
	}))
	require.NoError(t, err)
	uS1()
	require.Greater(t, sstReads.Load(), int32(0), "size change on SST must bypass cache")
	require.Equal(t, int64(len(payloadLonger)), fS1[0].Size)
	require.Equal(t, crc32.Checksum(payloadLonger, tbl), fS1[0].CRC32C)

	sstReads.Store(0)
	_, fS2, uS2, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadLonger,
	}))
	require.NoError(t, err)
	uS2()
	require.Zero(t, sstReads.Load(), "updated size/CRC entry must hit cache on subsequent pin")
	require.Equal(t, fS1, fS2)

	// 8. 0-byte .sst file caches CRC 0 and hits cache on 2nd pin.
	sstReads.Store(0)
	_, fZ1, uZ1, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000099.sst": nil,
	}))
	require.NoError(t, err)
	uZ1()
	require.Len(t, fZ1, 1)
	require.Zero(t, fZ1[0].Size)
	require.Zero(t, fZ1[0].CRC32C)
	require.Greater(t, sstReads.Load(), int32(0), "first pin of 0-byte .sst reads once to EOF")

	sstReads.Store(0)
	_, fZ2, uZ2, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000099.sst": nil,
	}))
	require.NoError(t, err)
	uZ2()
	require.Zero(t, sstReads.Load(), "second pin of 0-byte .sst must hit cache with 0 ReadAt")
	require.Equal(t, fZ1, fZ2)

	// 9. Quarantine invalidates cached SST CRCs even when same name & size reappear.
	_, fQ1, uQ1, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadA,
	}))
	require.NoError(t, err)
	uQ1()
	require.Equal(t, crc32.Checksum(payloadA, tbl), fQ1[0].CRC32C)

	require.NoError(t, mgr.Quarantine("", 42, time.Unix(1_700_000_042, 0), slog.LevelInfo))
	sstReads.Store(0)
	_, fQ2, uQ2, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadB,
	}))
	require.NoError(t, err)
	uQ2()
	require.Greater(t, sstReads.Load(), int32(0), "Quarantine must invalidate cached SST CRCs")
	require.Equal(t, crc32.Checksum(payloadB, tbl), fQ2[0].CRC32C)

	// 10. PrepareInstallStaging rejects concurrent BeginPin, and AbortInstall invalidates cache.
	require.NoError(t, mgr.PrepareInstallStaging())
	_, err = mgr.BeginPin(writeSynthCkpt(map[string][]byte{"000001.sst": payloadA}))
	require.ErrorIs(t, err, pebblesnap.ErrPinNotActive, "BeginPin must be rejected during active install")
	require.NoError(t, mgr.AbortInstall())

	sstReads.Store(0)
	_, fA1, uA1, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadA,
	}))
	require.NoError(t, err)
	uA1()
	require.Greater(t, sstReads.Load(), int32(0), "AbortInstall must invalidate cached SST CRCs")
	require.Equal(t, crc32.Checksum(payloadA, tbl), fA1[0].CRC32C)

	// 11. EnsureInitialized rotates SnapshotInstanceID and invalidates cache when needsInit runs.
	require.NoError(t, base.RemoveAll(mgr.Dir()))
	instBeforeInit := mgr.SnapshotInstanceID()
	require.NoError(t, mgr.EnsureInitialized(func(initDir string) error {
		return writeSynthCkpt(map[string][]byte{"000001.sst": payloadB})(initDir)
	}))
	require.NotEqual(t, instBeforeInit, mgr.SnapshotInstanceID(), "EnsureInitialized must rotate SnapshotInstanceID")
	sstReads.Store(0)
	_, fI1, uI1, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadB,
	}))
	require.NoError(t, err)
	uI1()
	require.Greater(t, sstReads.Load(), int32(0), "EnsureInitialized must invalidate cached SST CRCs")
	require.Equal(t, crc32.Checksum(payloadB, tbl), fI1[0].CRC32C)

	// 12. BeginPin + RotateInstanceID + FinishPin: pre-rotation pin must NOT poison post-rotation cache.
	preRotPin, err := mgr.BeginPin(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadA,
	}))
	require.NoError(t, err)
	mgr.RotateInstanceID()
	fPre, uPre, err := mgr.FinishPin(preRotPin)
	require.NoError(t, err)
	uPre()
	require.Equal(t, crc32.Checksum(payloadA, tbl), fPre[0].CRC32C)

	sstReads.Store(0)
	_, fPost, uPost, err := mgr.PinWithHandle(writeSynthCkpt(map[string][]byte{
		"000001.sst": payloadB,
	}))
	require.NoError(t, err)
	uPost()
	require.Greater(t, sstReads.Load(), int32(0), "pre-rotation FinishPin must not populate post-rotation cache")
	require.Equal(t, crc32.Checksum(payloadB, tbl), fPost[0].CRC32C)
}

func TestCommitInstallSyncParentDirFailureStillInvalidatesCRCCache(t *testing.T) {
	base := vfs.NewMem()
	ffs := &faultVFS{FS: base}
	mgr, err := pebblesnap.NewManager("/data/db", ffs)
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	tbl := crc32.MakeTable(crc32.Castagnoli)
	payloadA := []byte("commit-sync-fail-payload-a")
	payloadB := []byte("commit-sync-fail-payload-b")
	require.Len(t, payloadB, len(payloadA))

	writeCkpt := func(data []byte) func(string) error {
		return func(destDir string) error {
			if err := base.MkdirAll(destDir, 0o755); err != nil {
				return err
			}
			f, err := base.Create(base.PathJoin(destDir, "000001.sst"), vfs.WriteCategoryUnspecified)
			if err != nil {
				return err
			}
			_, err = f.Write(bytes.Clone(data))
			if err != nil {
				_ = f.Close()
				return err
			}
			return f.Close()
		}
	}

	_, f1, u1, err := mgr.PinWithHandle(writeCkpt(payloadA))
	require.NoError(t, err)
	u1()
	require.Equal(t, crc32.Checksum(payloadA, tbl), f1[0].CRC32C)

	require.NoError(t, mgr.PrepareInstallStaging())
	require.NoError(t, mgr.WriteChunk("000001.sst", 0, payloadB))
	require.NoError(t, mgr.FinalizeFile("000001.sst", crc32.Checksum(payloadB, tbl)))

	// Fail the 2nd SyncDir inside CommitInstall (1st is SyncDir(stagingDir), 2nd is SyncParentDir after Rename).
	instBefore := mgr.SnapshotInstanceID()
	ffs.syncDirErrs = []error{nil, errFaultSyncDir}
	err = mgr.CommitInstall("")
	require.ErrorIs(t, err, errFaultSyncDir)
	require.NotEqual(t, instBefore, mgr.SnapshotInstanceID(), "CommitInstall must still rotate SnapshotInstanceID on post-rename SyncParentDir error")

	// Next pin must NOT serve stale payloadA CRC.
	_, f2, u2, err := mgr.PinWithHandle(writeCkpt(payloadB))
	require.NoError(t, err)
	u2()
	require.Equal(t, crc32.Checksum(payloadB, tbl), f2[0].CRC32C)
}

func TestFinishPinConcurrentOverlappingPinsRace(t *testing.T) {
	base := vfs.NewMem()
	mgr, err := pebblesnap.NewManager("/data/db", base)
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	db := openTestPebble(t, mgr.Dir(), base)
	defer func() { _ = db.Close() }()
	for i := range 5 {
		require.NoError(t, db.Set([]byte(fmt.Sprintf("k%d", i)), bytes.Repeat([]byte{'a' + byte(i)}, 8<<10), pebble.NoSync))
		require.NoError(t, db.Flush())
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers*3)
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 3 {
				pinID, err := mgr.BeginPin(func(destDir string) error {
					return db.Checkpoint(destDir)
				})
				if err != nil {
					errs <- err
					return
				}
				if id == 0 && iter == 1 {
					mgr.RotateInstanceID()
				}
				files, unpin, err := mgr.FinishPin(pinID)
				if err != nil {
					errs <- err
					return
				}
				if len(files) == 0 {
					unpin()
					errs <- errors.New("expected non-empty checkpoint files")
					return
				}
				unpin()
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

type shortReadVFS struct {
	vfs.FS
	fakeStatSize int64
	zeroRead     bool
}

func (s *shortReadVFS) Stat(name string) (vfs.FileInfo, error) {
	fi, err := s.FS.Stat(name)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() && strings.HasSuffix(name, ".sst") && s.fakeStatSize > 0 {
		return fakeSizeFI{FileInfo: fi, sz: s.fakeStatSize}, nil
	}
	return fi, nil
}

func (s *shortReadVFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	f, err := s.FS.Open(name, opts...)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(name, ".sst") && s.zeroRead {
		return &zeroReadVFSFile{File: f}, nil
	}
	return f, nil
}

type zeroReadVFSFile struct {
	vfs.File
}

func (f *zeroReadVFSFile) ReadAt(_ []byte, _ int64) (int, error) {
	return 0, nil
}

func TestFinishPinRejectsShortReadAndZeroProgressWithoutPoisoningCache(t *testing.T) {
	base := vfs.NewMem()
	sfs := &shortReadVFS{FS: base, fakeStatSize: 1024}
	mgr, err := pebblesnap.NewManager("/data/db", sfs)
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	payload := []byte("real-short-sst-payload")
	writeCkpt := func(destDir string) error {
		if err := base.MkdirAll(destDir, 0o755); err != nil {
			return err
		}
		f, err := base.Create(base.PathJoin(destDir, "000001.sst"), vfs.WriteCategoryUnspecified)
		if err != nil {
			return err
		}
		if _, err := f.Write(bytes.Clone(payload)); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}

	// Case 1: Stat reports 1024 bytes but ReadAt hits EOF after len(payload) bytes.
	pin1, err := mgr.BeginPin(writeCkpt)
	require.NoError(t, err)
	ckptDir1 := fmt.Sprintf("%s.ckpt-%d", mgr.Dir(), pin1)
	_, _, err = mgr.FinishPin(pin1)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, statErr := base.Stat(ckptDir1)
	require.True(t, errors.Is(statErr, os.ErrNotExist), "failed FinishPin must clean up checkpoint dir")

	// Case 2: ReadAt returns (0, nil) -> must fail with io.ErrUnexpectedEOF (no infinite loop).
	sfs.fakeStatSize = 0
	sfs.zeroRead = true
	pin2, err := mgr.BeginPin(writeCkpt)
	require.NoError(t, err)
	_, _, err = mgr.FinishPin(pin2)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	// Case 3: Restore normal reads -> FinishPin computes real CRC (cache was not poisoned).
	sfs.zeroRead = false
	_, files, unpin, err := mgr.PinWithHandle(writeCkpt)
	require.NoError(t, err)
	defer unpin()
	require.Len(t, files, 1)
	require.Equal(t, int64(len(payload)), files[0].Size)
	require.Equal(t, crc32.Checksum(payload, crc32.MakeTable(crc32.Castagnoli)), files[0].CRC32C)
}
