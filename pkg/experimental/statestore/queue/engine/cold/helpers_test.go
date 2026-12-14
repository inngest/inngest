package coldqueue

import (
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// hookFS wraps *sim.SimFS with per-operation/per-file deterministic hooks for
// concurrency, ordering, and fault-injection tests.
type hookFS struct {
	*sim.SimFS

	mu          sync.Mutex
	onWriteAt   func(name string, p []byte, off int64) error
	onReadAt    func(name string, p []byte, off int64) error
	onFdatasync func(name string) error
	onSyncDir   func() error
	onSize      func(name string) error
}

func newHookFS(seed uint64) *hookFS {
	sfs := sim.NewSimFS(sim.NewRand(seed))
	sfs.SetRequireAlignedIO(PageSize)
	return &hookFS{SimFS: sfs}
}

func (h *hookFS) Open(name string) (sys.File, error) {
	f, err := h.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &hookFile{File: f, parent: h, name: name}, nil
}

func (h *hookFS) SyncDir() error {
	h.mu.Lock()
	fn := h.onSyncDir
	h.mu.Unlock()
	if fn != nil {
		if err := fn(); err != nil {
			return err
		}
	}
	return h.SimFS.SyncDir()
}

type hookFile struct {
	sys.File
	parent *hookFS
	name   string
}

func (f *hookFile) Pwrite(p []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	fn := f.parent.onWriteAt
	f.parent.mu.Unlock()
	if fn != nil {
		if err := fn(f.name, p, off); err != nil {
			return 0, err
		}
	}
	return f.File.Pwrite(p, off)
}

func (f *hookFile) Pread(p []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	fn := f.parent.onReadAt
	f.parent.mu.Unlock()
	if fn != nil {
		if err := fn(f.name, p, off); err != nil {
			return 0, err
		}
	}
	return f.File.Pread(p, off)
}

func (f *hookFile) Fdatasync() error {
	f.parent.mu.Lock()
	fn := f.parent.onFdatasync
	f.parent.mu.Unlock()
	if fn != nil {
		if err := fn(f.name); err != nil {
			return err
		}
	}
	return f.File.Fdatasync()
}

func (f *hookFile) Size() (int64, error) {
	f.parent.mu.Lock()
	fn := f.parent.onSize
	f.parent.mu.Unlock()
	if fn != nil {
		if err := fn(f.name); err != nil {
			return 0, err
		}
	}
	return f.File.Size()
}

func itemIDs(items []ColdItem) []ItemKey {
	out := make([]ItemKey, len(items))
	for i, it := range items {
		out[i] = it.ItemIDHash
	}
	return out
}

// copySnapshotToStore streams all pinned files from sender to receiver using
// ReadSnapshotChunkForPin / WriteSnapshotChunk / FinalizeSnapshotFile.
func copySnapshotToStore(t *testing.T, sender *ODirectFIFOWheelStore, pinID uint64, files []SnapshotFile, receiver *ODirectFIFOWheelStore) {
	t.Helper()
	buf := make([]byte, 64<<10)
	for _, f := range files {
		var off int64
		for off < f.Size {
			n, err := sender.ReadSnapshotChunkForPin(pinID, f.Name, off, buf)
			if n > 0 {
				if werr := receiver.WriteSnapshotChunk(f.Name, off, buf[:n]); werr != nil {
					t.Fatalf("WriteSnapshotChunk(%s, %d): %v", f.Name, off, werr)
				}
				off += int64(n)
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("ReadSnapshotChunkForPin(%s, %d): %v", f.Name, off, err)
			}
		}
		if err := receiver.FinalizeSnapshotFile(f.Name, f.Checksum); err != nil {
			t.Fatalf("FinalizeSnapshotFile(%s): %v", f.Name, err)
		}
	}
}
