package coldlog

import (
	"errors"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// oneErrorFS delivers one fsync error to one caller, as Linux does.  after the
// kernel reports the error, afterErr runs before the caller sees it.
type oneErrorFS struct {
	sys.FileStore
	afterErr func()
}

func (f *oneErrorFS) deliver(err error) error {
	if err != nil {
		f.afterErr()
	}
	return err
}

func (f *oneErrorFS) SyncDir() error { return f.deliver(f.FileStore.SyncDir()) }

func (f *oneErrorFS) Open(name string) (sys.File, error) {
	file, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &oneErrorFile{File: file, fs: f}, nil
}

type oneErrorFile struct {
	sys.File
	fs *oneErrorFS
}

func (f *oneErrorFile) Fdatasync() error { return f.fs.deliver(f.File.Fdatasync()) }

// one caller receives the only error of a failed fsync.  before that caller can
// halt the store, a second caller fsyncs the same file or directory.  the second
// fsync returns success, but it must not release the WAL records.
func TestConcurrentSyncKeepsWALFloorAfterFailedFsync(t *testing.T) {
	syncAll := func(st *Store) error { return st.SyncAll() }
	seal := func(st *Store) error {
		_, _, err := st.Seal(1)
		return err
	}
	remove := func(st *Store) error {
		_, err := st.MarkEligibleForRecycle(1)
		return err
	}
	for _, tc := range []struct {
		name string
		// failOn is the fsync of first that fails, counted from 1.
		failOn int
		first  func(*Store) error
		second func(*Store) error
	}{
		{
			name:   "sync data then seal",
			failOn: 1,
			first:  syncAll,
			second: seal,
		},
		{
			name:   "sync directory then seal",
			failOn: 2,
			first:  syncAll,
			second: seal,
		},
		{
			name:   "sync data then sync",
			failOn: 1,
			first:  syncAll,
			second: syncAll,
		},
		{
			name:   "delete a segment then seal",
			failOn: 1,
			first:  remove,
			second: seal,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk := newAlignedSimFS(9501)
			race := &oneErrorFS{FileStore: disk}
			count := &syncHookFS{FileStore: race}
			st := openTestStore(t, count, nil, 0, nil)
			mustAppend(t, st, 1)
			if old, _, err := st.Seal(1); err != nil || old.SegmentID != 1 {
				t.Fatalf("Seal = %+v, %v", old, err)
			}
			ref := mustAppend(t, st, 42)

			var calls atomic.Int64
			count.hook = func() error {
				if calls.Add(1) == int64(tc.failOn) {
					disk.InjectSyncError(syscall.EIO, 1)
				}
				return nil
			}
			second := make(chan error, 1)
			race.afterErr = func() {
				go func() { second <- tc.second(st) }()
				select {
				case err := <-second:
					second <- err
				case <-time.After(200 * time.Millisecond):
				}
			}
			if err := tc.first(st); !errors.Is(err, ErrColdHalted) {
				t.Fatalf("first caller = %v, want ErrColdHalted", err)
			}
			if err := <-second; !errors.Is(err, ErrColdHalted) {
				t.Errorf("second caller = %v, want ErrColdHalted", err)
			}
			count.hook = nil
			if got := st.WALReclaimFloor(); got != 42 {
				t.Errorf("WALReclaimFloor = %d, want 42", got)
			}
			if info, ok := st.SegmentInfo(ref.SegmentID); !ok || info.Sealed {
				t.Errorf("segment %d is sealed over records that are not on disk", ref.SegmentID)
			}
			_ = st.Close()
		})
	}
}

// the directory fsync of an install marker fails while SyncAll is between its
// file fsync and its directory fsync.  SyncAll must not release the WAL records.
func TestSyncKeepsWALFloorWhenInstallMarkerFsyncFails(t *testing.T) {
	disk := newAlignedSimFS(9503)
	race := &oneErrorFS{FileStore: disk}
	hook := &syncHookFS{FileStore: race}
	st := openTestStore(t, hook, nil, 0, nil)
	mustAppend(t, st, 42)

	installed := make(chan error, 1)
	errTaken := make(chan struct{})
	synced := make(chan struct{})
	race.afterErr = func() {
		close(errTaken)
		select {
		case <-synced:
		case <-time.After(200 * time.Millisecond):
		}
	}
	var once atomic.Bool
	hook.hook = func() error {
		if once.CompareAndSwap(false, true) {
			disk.InjectSyncError(syscall.EIO, 1)
			go func() { installed <- st.BeginInstall() }()
			<-errTaken
		}
		return nil
	}
	err := st.SyncAll()
	close(synced)
	if !errors.Is(err, ErrColdHalted) {
		t.Errorf("SyncAll = %v, want ErrColdHalted", err)
	}
	if err := <-installed; !errors.Is(err, ErrColdHalted) {
		t.Errorf("BeginInstall = %v, want ErrColdHalted", err)
	}
	if got := st.WALReclaimFloor(); got != 42 {
		t.Errorf("WALReclaimFloor = %d, want 42", got)
	}
	_ = st.Close()
}

// the footer of a sealed segment is in the page cache only, because its fsync
// failed or the process stopped before it.  the next process reports the segment
// as sealed, so the footer must survive a power loss.
func TestReopenSavesSealedFooter(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*sim.SimFS) error
	}{
		{
			name: "failed fsync",
			stop: func(disk *sim.SimFS) error {
				disk.InjectSyncError(syscall.EIO, 1)
				return nil
			},
		},
		{
			name: "killed before fsync",
			stop: func(disk *sim.SimFS) error {
				disk.Kill()
				return syscall.EIO
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disk := newAlignedSimFS(9502)
			fs := &syncHookFS{FileStore: disk}
			st := openTestStore(t, fs, nil, 0, nil)
			mustAppend(t, st, 1)
			if _, _, err := st.Seal(1); err != nil {
				t.Fatalf("Seal: %v", err)
			}
			ref := mustAppend(t, st, 2)
			// another stream has a sealed segment with a higher id.
			if _, err := st.Append(2, 3, 0, nil, []byte("other")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if _, _, err := st.Seal(2); err != nil {
				t.Fatalf("Seal: %v", err)
			}
			if err := st.SyncAll(); err != nil {
				t.Fatalf("SyncAll: %v", err)
			}
			calls := 0
			fs.hook = func() error {
				calls++
				if calls == 2 {
					return tc.stop(disk)
				}
				return nil
			}
			if _, _, err := st.Seal(1); !errors.Is(err, ErrColdHalted) {
				t.Fatalf("Seal = %v, want ErrColdHalted", err)
			}
			fs.hook = nil
			disk.Kill()
			_ = st.Close()

			st = openTestStore(t, fs, nil, 0, nil)
			before, ok := st.SegmentInfo(ref.SegmentID)
			if !ok || !before.Sealed {
				t.Fatalf("segment after open = %+v, want sealed", before)
			}
			disk.Crash(sim.PowerLossDropAll)
			_ = st.Close()

			st = openTestStore(t, fs, nil, 0, nil)
			defer st.Close()
			after, ok := st.SegmentInfo(ref.SegmentID)
			if !ok || !after.Sealed || after.FileSize != before.FileSize || after.FullFileCRC32C != before.FullFileCRC32C {
				t.Fatalf("segment after a power loss = %+v, want %+v", after, before)
			}
			requireRecord(t, st, ref, 2)
		})
	}
}
