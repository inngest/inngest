// Package sys provides clock and file interfaces and checks for reads of
// freed memory.  the storage engines use the same interfaces with the OS and
// with sim, so crash tests can exercise the production recovery code with a
// simulated clock and disk.
package sys

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/oklog/ulid/v2"
)

// PoisonPattern is the 4-byte marker (0xDEADBEEF) written into freed off-heap
// slab chunks in debug/simulation builds to catch use-after-free reads.
var PoisonPattern = [4]byte{0xDE, 0xAD, 0xBE, 0xEF}

// PoisonFill overwrites b with PoisonPattern (0xDEADBEEF) to surface UAF reads.
func PoisonFill(b []byte) {
	for i := range b {
		b[i] = PoisonPattern[i&3]
	}
}

// IsPoisoned reports whether a non-empty slice matches PoisonPattern at every byte.
func IsPoisoned(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for i := range b {
		if b[i] != PoisonPattern[i&3] {
			return false
		}
	}
	return true
}

// Timer is a cancellable/resettable timer returned by Clock.
type Timer interface {
	Stop() bool
	Reset(d time.Duration) bool
}

// Clock abstracts wall-clock and monotonic time so engine and cluster code run
// identically under real wall time and single-threaded discrete-event simulation.
type Clock interface {
	// Now returns the current wall-clock time (may include skew in simulation).
	Now() time.Time
	// NowMS returns the current wall-clock time in Unix milliseconds.
	NowMS() int64
	// MonoNow returns a monotonically non-decreasing duration since process start.
	MonoNow() time.Duration
	// AfterFunc schedules fn to run after duration d on this clock.
	AfterFunc(d time.Duration, fn func()) Timer
}

// RealClock is the production Clock implementation backed by the OS clock.
type RealClock struct {
	start time.Time
}

// NewRealClock constructs a RealClock anchored at the current monotonic instant.
func NewRealClock() *RealClock {
	return &RealClock{start: time.Now()}
}

func (c *RealClock) Now() time.Time         { return time.Now() }
func (c *RealClock) NowMS() int64           { return time.Now().UnixMilli() }
func (c *RealClock) MonoNow() time.Duration { return time.Since(c.start) }

func (c *RealClock) AfterFunc(d time.Duration, fn func()) Timer {
	return &realTimer{t: time.AfterFunc(d, fn)}
}

type realTimer struct{ t *time.Timer }

func (rt *realTimer) Stop() bool                 { return rt.t.Stop() }
func (rt *realTimer) Reset(d time.Duration) bool { return rt.t.Reset(d) }

// File is the minimal random-access durable file interface shared by the
// production OS implementation and fault-injecting simulation filesystems.
type File interface {
	Pread(p []byte, off int64) (int, error)
	Pwrite(p []byte, off int64) (int, error)
	Fdatasync() error
	Truncate(size int64) error
	Size() (int64, error)
	Close() error
}

// Preallocator is optionally implemented by File implementations (such as
// Linux OS files) to preallocate disk extents without changing logical file
// size, minimizing extent-allocation metadata updates during Fdatasync.
type Preallocator interface {
	Preallocate(size int64) error
}

// PageCacheAdviser is optionally implemented by File implementations (such
// as Linux OS files) to drop sequential/cold pages from the OS page cache
// so multi-terabyte cold block scans and snapshot transfers do not evict
// anonymous mmap RunIndex pages or trigger kswapd stalls.
type PageCacheAdviser interface {
	AdviseDontNeed(off, length int64) error
}

// FileStore manages the files in one directory, such as WAL segments,
// checkpoints, Raft snapshots, or 4 MiB O_DIRECT blocks.  File.Fdatasync saves
// file bytes and FileStore.SyncDir saves directory entries, so callers need
// both when a new file and its name must survive a power loss.
type FileStore interface {
	Open(name string) (File, error)
	Remove(name string) error
	Rename(oldName, newName string) error
	List() ([]string, error)
	SyncDir() error
}

// ErrLocked is returned by Locker.Lock when another owner has the lock.
var ErrLocked = errors.New("statestore/sys: lock is taken by another owner")

// Locker is optionally implemented by a FileStore that can give one owner
// exclusive use of a named lock in its directory.  A store such as the WAL,
// the cold store or the spill store takes its own lock name at open, so two
// processes that point at the same directory cannot write the same files.
type Locker interface {
	// Lock takes the exclusive lock name and returns at once.  It returns
	// an error that wraps ErrLocked when another owner has the lock.
	// Closing the returned io.Closer releases the lock.
	Lock(name string) (io.Closer, error)
}

// DiskSpaceProvider is optionally implemented by a FileStore that can
// report available and total disk space for its backing directory.
type DiskSpaceProvider interface {
	DiskSpace() (freeBytes, totalBytes uint64, ok bool)
}

// OSFileStore is the production FileStore backed by the real OS filesystem.
// On unix platforms with flock and on Windows (LockFileEx) it also implements
// Locker. On other platforms it does not, and stores open without a directory
// lock.
type OSFileStore struct {
	dir string
}

// NewOSFileStore creates dir if needed and returns an OSFileStore rooted there.
func NewOSFileStore(dir string) (*OSFileStore, error) {
	if err := MkdirAllSynced(osDirs, dir); err != nil {
		return nil, err
	}
	return &OSFileStore{dir: dir}, nil
}

// DirStore is the directory part of a filesystem that MkdirAllSynced uses.
type DirStore interface {
	Exists(dir string) (bool, error)
	MkdirAll(dir string) error
	SyncDir(dir string) error
	ParentDir(dir string) string
}

// MkdirAllSynced creates dir and each missing parent.  it then syncs dir and
// each parent up to the first one that existed before, and it syncs dir and
// its parent also when dir exists.  without these syncs a power loss can delete
// a new directory and every file in it, also a file that was synced.
func MkdirAllSynced(fs DirStore, dir string) error {
	missing := 0
	for d := dir; ; {
		ok, err := fs.Exists(d)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		missing++
		parent := fs.ParentDir(d)
		if parent == d {
			break
		}
		d = parent
	}
	if err := fs.MkdirAll(dir); err != nil {
		return err
	}
	if err := fs.SyncDir(dir); err != nil {
		return err
	}
	for d, i := dir, 0; i < max(missing, 1); i++ {
		parent := fs.ParentDir(d)
		if parent == d {
			break
		}
		if err := fs.SyncDir(parent); err != nil {
			return err
		}
		d = parent
	}
	return nil
}

// OSDirs is the DirStore of the OS filesystem.
var OSDirs DirStore = osDirStore{}

// osDirs is the DirStore that NewOSFileStore uses.  tests replace it to record
// the directory syncs.
var osDirs = OSDirs

type osDirStore struct{}

func (osDirStore) Exists(dir string) (bool, error) {
	_, err := os.Stat(dir)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (osDirStore) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o755) }

func (osDirStore) SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (osDirStore) ParentDir(dir string) string { return filepath.Dir(dir) }

func (s *OSFileStore) Open(name string) (File, error) {
	f, err := os.OpenFile(filepath.Join(s.dir, name), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	return &osFile{f: f}, nil
}

func (s *OSFileStore) Remove(name string) error {
	return os.Remove(filepath.Join(s.dir, name))
}

func (s *OSFileStore) Rename(oldName, newName string) error {
	return os.Rename(filepath.Join(s.dir, oldName), filepath.Join(s.dir, newName))
}

func (s *OSFileStore) List() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func (s *OSFileStore) SyncDir() error {
	d, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type osFile struct{ f *os.File }

func (o *osFile) Pread(p []byte, off int64) (int, error)  { return o.f.ReadAt(p, off) }
func (o *osFile) Pwrite(p []byte, off int64) (int, error) { return o.f.WriteAt(p, off) }
func (o *osFile) Truncate(size int64) error               { return o.f.Truncate(size) }
func (o *osFile) Close() error                            { return o.f.Close() }
func (o *osFile) Size() (int64, error) {
	st, err := o.f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

var (
	_ DiskSpaceProvider = (*OSFileStore)(nil)
	_ Preallocator      = (*osFile)(nil)
	_ PageCacheAdviser  = (*osFile)(nil)
)

// PauseDeleteRecorder observes pause deletions triggered by RunService.Delete
// so conformance tests and production adapters handle cascading pause deletion.
type PauseDeleteRecorder interface {
	DeletePausesForRun(ctx context.Context, runID ulid.ULID, workspaceID uuid.UUID) error
}

// ResourceStats reports engine resource accounting for quiescence conservation
// checks (0 leaked DRAM slabs, 0 leaked 4 MB NVMe blocks, 0 WAL pin leaks).
type ResourceStats struct {
	LiveRuns             int64
	AllocatedHotChunks   int64
	AllocatedColdBlocks  int64
	AllocatedJumboBlocks int64
	PinnedWALSegments    int64
}

// ConservationReporter is implemented by storage engines to expose exact
// resource accounting for quiescence conservation checks.
type ConservationReporter interface {
	ResourceStats() ResourceStats
}
