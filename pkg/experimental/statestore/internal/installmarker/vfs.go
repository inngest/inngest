package installmarker

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// SyncDirVFS fsyncs dir on fs. On Pebble's MemFS, relative root "." may report
// os.ErrNotExist when opened as "." and requires "".
func SyncDirVFS(fs vfs.FS, dir string) error {
	d, err := fs.OpenDir(dir)
	if err != nil && dir == "." && errors.Is(err, os.ErrNotExist) {
		d, err = fs.OpenDir("")
	}
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// SyncParentDirVFS fsyncs parent directory dir on fs, using os.Open directly
// for vfs.Default so parent directories outside a Pebble DB root are synced
// reliably.
func SyncParentDirVFS(fs vfs.FS, dir string) error {
	if fs == vfs.Default {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		syncErr := d.Sync()
		closeErr := d.Close()
		if syncErr != nil {
			return syncErr
		}
		return closeErr
	}
	return SyncDirVFS(fs, dir)
}

// VFSDirs adapts a Pebble vfs.FS to sys.DirStore for sys.MkdirAllSynced.
type VFSDirs struct {
	FS vfs.FS
}

func (d VFSDirs) Exists(dir string) (bool, error) {
	_, err := d.FS.Stat(dir)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (d VFSDirs) MkdirAll(dir string) error   { return d.FS.MkdirAll(dir, 0o755) }
func (d VFSDirs) SyncDir(dir string) error    { return SyncParentDirVFS(d.FS, dir) }
func (d VFSDirs) ParentDir(dir string) string { return d.FS.PathDir(dir) }

type vfsBackend struct {
	fs  vfs.FS
	dir string
}

func (b vfsBackend) markerPath(name string) string {
	return b.fs.PathJoin(b.dir, name)
}

func (b vfsBackend) exists(name string) (bool, error) {
	path := b.markerPath(name)
	_, err := b.fs.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("installmarker: stat %s: %w", path, err)
}

func (b vfsBackend) ensureDir() error {
	return sys.MkdirAllSynced(VFSDirs{FS: b.fs}, b.dir)
}

func (b vfsBackend) openForWrite(name string, existed bool) (markerFile, error) {
	path := b.markerPath(name)
	var (
		f   vfs.File
		err error
	)
	// An existing marker is opened in place via OpenReadWrite (never Create,
	// which unlinks first on Pebble VFS) so a pre-existing marker is never
	// lost on write failure.
	if existed {
		f, err = b.fs.OpenReadWrite(path, vfs.WriteCategoryUnspecified)
	} else {
		f, err = b.fs.Create(path, vfs.WriteCategoryUnspecified)
	}
	if err != nil {
		return nil, err
	}
	return vfsMarkerFile{f: f}, nil
}

func (b vfsBackend) remove(name string) error {
	return b.fs.Remove(b.markerPath(name))
}

func (b vfsBackend) syncDir() error {
	return SyncParentDirVFS(b.fs, b.dir)
}

func (b vfsBackend) ignoreMissingDirOnRemove() bool {
	return true
}

type vfsMarkerFile struct {
	f vfs.File
}

func (f vfsMarkerFile) writePayload() error {
	data := []byte("inprogress\n")
	for written := 0; written < len(data); {
		n, err := f.f.Write(data[written:])
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		written += n
	}
	return nil
}

func (f vfsMarkerFile) sync() error  { return f.f.Sync() }
func (f vfsMarkerFile) close() error { return f.f.Close() }

// HasVFS reports whether FileName exists inside dir on fs. Any non-NotExist
// Stat error is returned directly and never downgraded to (false, nil).
func HasVFS(fs vfs.FS, dir string) (bool, error) {
	if fs == nil {
		return false, nil
	}
	return hasMarker(vfsBackend{fs: fs, dir: dir}, FileName)
}

// WriteVFS durably creates and syncs FileName inside dir on fs using the exact
// same pre-existence, cleanup, and ErrIndeterminate guarantees as Write.
func WriteVFS(fs vfs.FS, dir string) error {
	if fs == nil {
		return nil
	}
	return writeMarker(vfsBackend{fs: fs, dir: dir}, FileName)
}

// RemoveVFS durably removes FileName inside dir on fs and syncs dir. Missing
// markers (and missing marker directories) are idempotent; any other remove or
// directory sync failure returns an error wrapping ErrIndeterminate.
func RemoveVFS(fs vfs.FS, dir string) error {
	if fs == nil {
		return nil
	}
	return removeMarker(vfsBackend{fs: fs, dir: dir}, FileName)
}
