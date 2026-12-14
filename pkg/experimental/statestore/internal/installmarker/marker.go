// Package installmarker manages the durable crash marker ("install.inprogress")
// that forces a shard to reopen in NeedsCatchup until a snapshot install
// completes cleanly.
package installmarker

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// FileName is the canonical filename for the durable install-in-progress marker.
const FileName = "install.inprogress"

// alignedMarkerSize is 4 KiB so marker writes satisfy O_DIRECT / aligned-I/O
// filesystems (such as SimFS with SetRequireAlignedIO(4096)) as well as
// standard OS filesystems.
const alignedMarkerSize = 4096

// ErrIndeterminate is wrapped when an install marker operation fails in a state
// where the marker's on-disk presence cannot be ruled out (for example, listing
// failed before write, the marker already existed before a failed write, or
// cleanup removal / directory sync failed after a write or remove failure).
// Callers must keep the shard fenced in NeedsCatchup without releasing its
// shared WAL floor until a clean snapshot install or durable marker write
// resolves the state.
var ErrIndeterminate = errors.New("statestore/installmarker: install marker state indeterminate")

// markerFile is the minimal file interface used by the unified marker
// implementation across both sys.FileStore and Pebble vfs.FS backends.
type markerFile interface {
	writePayload() error
	sync() error
	close() error
}

// markerBackend adapts a storage backend (sys.FileStore or Pebble vfs.FS) to
// the single unified Has/Write/Remove implementation below.
type markerBackend interface {
	exists(name string) (bool, error)
	ensureDir() error
	openForWrite(name string, existed bool) (markerFile, error)
	remove(name string) error
	syncDir() error
	ignoreMissingDirOnRemove() bool
}

type fileStoreBackend struct {
	fs sys.FileStore
}

func (b fileStoreBackend) exists(name string) (bool, error) {
	names, err := b.fs.List()
	if err != nil {
		return false, fmt.Errorf("installmarker: list dir for %s: %w", name, err)
	}
	for _, n := range names {
		if n == name {
			return true, nil
		}
	}
	return false, nil
}

func (b fileStoreBackend) ensureDir() error { return nil }

func (b fileStoreBackend) openForWrite(name string, _ bool) (markerFile, error) {
	f, err := b.fs.Open(name)
	if err != nil {
		return nil, err
	}
	return fileStoreMarkerFile{f: f}, nil
}

func (b fileStoreBackend) remove(name string) error { return b.fs.Remove(name) }
func (b fileStoreBackend) syncDir() error           { return b.fs.SyncDir() }
func (b fileStoreBackend) ignoreMissingDirOnRemove() bool {
	return false
}

type fileStoreMarkerFile struct {
	f sys.File
}

func (f fileStoreMarkerFile) writePayload() error {
	var page [alignedMarkerSize]byte
	copy(page[:], "inprogress\n")
	return pwriteFull(f.f, page[:], 0)
}

func (f fileStoreMarkerFile) sync() error  { return f.f.Fdatasync() }
func (f fileStoreMarkerFile) close() error { return f.f.Close() }

func hasMarker(b markerBackend, name string) (bool, error) {
	return b.exists(name)
}

func writeMarker(b markerBackend, name string) error {
	existed, existErr := b.exists(name)
	if existErr != nil {
		return fmt.Errorf("installmarker: check %s before write (%w): %w", name, ErrIndeterminate, existErr)
	}
	if err := b.ensureDir(); err != nil {
		if existed {
			return fmt.Errorf("installmarker: mkdir for %s (%w): %w", name, ErrIndeterminate, err)
		}
		return fmt.Errorf("installmarker: mkdir for %s: %w", name, err)
	}

	cleanup := func(op string, opErr error) error {
		if existed {
			return fmt.Errorf("installmarker: %s %s (%w): %w", op, name, ErrIndeterminate, opErr)
		}
		if rmErr := b.remove(name); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("installmarker: %s %s (%w): %w (cleanup remove: %w)", op, name, ErrIndeterminate, opErr, rmErr)
		}
		if syncErr := b.syncDir(); syncErr != nil {
			return fmt.Errorf("installmarker: %s %s (%w): %w (cleanup syncdir: %w)", op, name, ErrIndeterminate, opErr, syncErr)
		}
		return fmt.Errorf("installmarker: %s %s: %w", op, name, opErr)
	}

	f, err := b.openForWrite(name, existed)
	if err != nil {
		if existed {
			return fmt.Errorf("installmarker: open %s (%w): %w", name, ErrIndeterminate, err)
		}
		return fmt.Errorf("installmarker: open %s: %w", name, err)
	}

	if err := f.writePayload(); err != nil {
		_ = f.close()
		return cleanup("write", err)
	}
	if err := f.sync(); err != nil {
		_ = f.close()
		return cleanup("fdatasync", err)
	}
	if err := f.close(); err != nil {
		return cleanup("close", err)
	}
	if err := b.syncDir(); err != nil {
		return cleanup("syncdir", err)
	}
	return nil
}

func removeMarker(b markerBackend, name string) error {
	rmErr := b.remove(name)
	notExist := errors.Is(rmErr, os.ErrNotExist)
	if rmErr != nil && !notExist {
		return fmt.Errorf("installmarker: remove %s (%w): %w", name, ErrIndeterminate, rmErr)
	}
	if syncErr := b.syncDir(); syncErr != nil {
		if notExist && b.ignoreMissingDirOnRemove() && errors.Is(syncErr, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("installmarker: syncdir after removing %s (%w): %w", name, ErrIndeterminate, syncErr)
	}
	return nil
}

// Has reports whether FileName exists in fs. Any I/O error from fs.List is
// returned directly and never downgraded to (false, nil).
func Has(fs sys.FileStore) (bool, error) {
	return HasNamed(fs, FileName)
}

// HasNamed reports whether name exists in fs. Any I/O error from fs.List is
// returned directly and never downgraded to (false, nil).
func HasNamed(fs sys.FileStore, name string) (bool, error) {
	if fs == nil {
		return false, nil
	}
	return hasMarker(fileStoreBackend{fs: fs}, name)
}

// Write durably creates and syncs FileName (Pwrite + Fdatasync + Close +
// SyncDir) in fs. If writing fails when the marker did not previously exist,
// Write removes the partial file and syncs the directory before returning the
// write error; if cleanup or pre-existence detection fails, or if the marker
// already existed before the failed write, the returned error wraps
// ErrIndeterminate and a pre-existing marker is never deleted.
func Write(fs sys.FileStore) error {
	return WriteNamed(fs, FileName)
}

// WriteNamed durably writes a named marker file in fs using the same
// indeterminate-failure and cleanup guarantees as Write.
func WriteNamed(fs sys.FileStore, name string) error {
	if fs == nil {
		return nil
	}
	return writeMarker(fileStoreBackend{fs: fs}, name)
}

// Remove durably removes FileName from fs and syncs the directory. Missing
// files (os.ErrNotExist) are treated idempotently while still syncing the
// directory. Any remove or SyncDir failure returns an error wrapping
// ErrIndeterminate.
func Remove(fs sys.FileStore) error {
	return RemoveNamed(fs, FileName)
}

// RemoveNamed durably removes a named marker file from fs using the same
// idempotency and indeterminate-failure guarantees as Remove.
func RemoveNamed(fs sys.FileStore, name string) error {
	if fs == nil {
		return nil
	}
	return removeMarker(fileStoreBackend{fs: fs}, name)
}

func pwriteFull(f sys.File, data []byte, off int64) error {
	for written := 0; written < len(data); {
		n, err := f.Pwrite(data[written:], off+int64(written))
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
