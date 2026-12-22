package coldlog

import (
	"errors"
	"syscall"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// syncHookFS runs hook before each file or directory fsync.  a non-nil hook
// result fails that fsync.
type syncHookFS struct {
	sys.FileStore
	hook func() error
}

func (f *syncHookFS) Open(name string) (sys.File, error) {
	file, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &syncHookFile{File: file, parent: f}, nil
}

func (f *syncHookFS) SyncDir() error {
	if f.hook != nil {
		if err := f.hook(); err != nil {
			return err
		}
	}
	return f.FileStore.SyncDir()
}

type syncHookFile struct {
	sys.File
	parent *syncHookFS
}

func (f *syncHookFile) Fdatasync() error {
	if f.parent.hook != nil {
		if err := f.parent.hook(); err != nil {
			return err
		}
	}
	return f.File.Fdatasync()
}

// failSync returns a hook that fails fsync number n, counted from 1.
func failSync(n int, err error) func() error {
	calls := 0
	return func() error {
		calls++
		if calls == n {
			return err
		}
		return nil
	}
}

func TestFsyncNoSpaceHaltsStore(t *testing.T) {
	appendOne := func(st *Store) error {
		_, err := st.Append(1, 42, 0, nil, []byte("payload"))
		return err
	}
	syncAll := func(st *Store) error { return st.SyncAll() }
	seal := func(st *Store) error {
		_, _, err := st.Seal(1)
		return err
	}
	for _, tc := range []struct {
		name string
		// setup runs before the fault is armed.
		setup  func(*Store) error
		failOn int
		op     func(*Store) error
	}{
		{
			name:   "segment header",
			failOn: 1,
			op:     appendOne,
		},
		{
			name:   "sync data",
			setup:  appendOne,
			failOn: 1,
			op:     syncAll,
		},
		{
			name:   "sync directory",
			setup:  appendOne,
			failOn: 2,
			op:     syncAll,
		},
		{
			name:   "seal data",
			setup:  appendOne,
			failOn: 1,
			op:     seal,
		},
		{
			name:   "seal directory",
			setup:  appendOne,
			failOn: 2,
			op:     seal,
		},
		{
			name:   "seal footer",
			setup:  appendOne,
			failOn: 3,
			op:     seal,
		},
		{
			name:   "import",
			failOn: 1,
			op: func(st *Store) error {
				w, err := st.NewImportSegmentWriter(9)
				if err != nil {
					return err
				}
				defer w.Close()
				if err := w.WriteChunk(0, make([]byte, PageSize)); err != nil {
					return err
				}
				return w.Sync()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &syncHookFS{FileStore: newAlignedSimFS(9301)}
			st := openTestStore(t, fs, nil, 0, nil)
			defer st.Close()
			if tc.setup != nil {
				if err := tc.setup(st); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			floor := st.WALReclaimFloor()
			fs.hook = failSync(tc.failOn, syscall.ENOSPC)
			if err := tc.op(st); !errors.Is(err, ErrColdHalted) || !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("failed fsync returned %v, want ErrColdHalted with ENOSPC", err)
			}
			if st.HaltedErr() == nil {
				t.Fatal("store accepts writes after a failed fsync")
			}
			if err := st.SyncAll(); !errors.Is(err, ErrColdHalted) {
				t.Fatalf("SyncAll after a failed fsync = %v, want ErrColdHalted", err)
			}
			if got := st.WALReclaimFloor(); got != floor {
				t.Fatalf("WALReclaimFloor = %d after a failed fsync, want %d", got, floor)
			}
		})
	}
}

// the store halts while the fsync of another sync is still running.  that fsync
// returns success, but it must not release the WAL records.
func TestSyncKeepsWALFloorWhenStoreHaltsDuringFsync(t *testing.T) {
	fs := &syncHookFS{FileStore: newAlignedSimFS(9302)}
	st := openTestStore(t, fs, nil, 0, nil)
	defer st.Close()
	if _, err := st.Append(1, 42, 0, nil, []byte("payload")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	fs.hook = func() error {
		_ = st.latchHalt(syscall.EIO)
		return nil
	}
	if err := st.SyncAll(); !errors.Is(err, ErrColdHalted) {
		t.Fatalf("SyncAll = %v, want ErrColdHalted", err)
	}
	if got := st.WALReclaimFloor(); got != 42 {
		t.Fatalf("WALReclaimFloor = %d, want 42", got)
	}
}
