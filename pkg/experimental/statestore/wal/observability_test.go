package wal_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type syncCountingFS struct {
	inner     sys.FileStore
	fdatasync atomic.Int64
	syncDir   atomic.Int64
}

type syncCountingFile struct {
	sys.File
	parent *syncCountingFS
}

func (f *syncCountingFile) Fdatasync() error {
	f.parent.fdatasync.Add(1)
	return f.File.Fdatasync()
}

func (fs *syncCountingFS) Open(name string) (sys.File, error) {
	f, err := fs.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &syncCountingFile{File: f, parent: fs}, nil
}

func (fs *syncCountingFS) Remove(name string) error {
	return fs.inner.Remove(name)
}

func (fs *syncCountingFS) Rename(oldName, newName string) error {
	return fs.inner.Rename(oldName, newName)
}

func (fs *syncCountingFS) List() ([]string, error) {
	return fs.inner.List()
}

func (fs *syncCountingFS) SyncDir() error {
	fs.syncDir.Add(1)
	return fs.inner.SyncDir()
}

func TestWALWithDisableSyncAppendsAndReplaysWithoutSync(t *testing.T) {
	base := sim.NewSimFS(sim.NewRand(7001))
	cfs := &syncCountingFS{inner: base}

	w, err := wal.Open(
		cfs,
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(1024),
		wal.WithDisableSync(true),
	)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}

	const count = 20
	for i := 0; i < count; i++ {
		payload := bytes.Repeat([]byte{byte('a' + i%26)}, 128)
		if _, err := w.AppendSync(wal.Record{
			Type:    wal.RecSaveStep,
			ShardID: 1,
			Term:    1,
			Payload: payload,
		}); err != nil {
			t.Fatalf("AppendSync(%d): %v", i, err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := w.SetCheckpoint(1, 5); err != nil {
		t.Fatalf("SetCheckpoint: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := cfs.fdatasync.Load(); got != 0 {
		t.Fatalf("Fdatasync called %d times with WithDisableSync(true), want 0", got)
	}
	if got := cfs.syncDir.Load(); got != 0 {
		t.Fatalf("SyncDir called %d times with WithDisableSync(true), want 0", got)
	}

	// Reopen (also with disableSync) and verify all records replay cleanly.
	w2, err := wal.Open(
		cfs,
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(1024),
		wal.WithDisableSync(true),
	)
	if err != nil {
		t.Fatalf("reopen wal.Open: %v", err)
	}
	defer func() { _ = w2.Close() }()

	replayed := 0
	if err := w2.ReplayShard(1, 0, func(r wal.Record) error {
		replayed++
		return nil
	}); err != nil {
		t.Fatalf("ReplayShard: %v", err)
	}
	if replayed != count {
		t.Fatalf("replayed %d records, want %d", replayed, count)
	}
	if got := cfs.fdatasync.Load(); got != 0 {
		t.Fatalf("Fdatasync called %d times after reopen/replay, want 0", got)
	}
	if got := cfs.syncDir.Load(); got != 0 {
		t.Fatalf("SyncDir called %d times after reopen/replay, want 0", got)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWALHaltAndCoordinatorForgetObservability(t *testing.T) {
	var logBuf lockedBuffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	fs := sim.NewSimFS(sim.NewRand(7002))
	w, err := wal.Open(fs, wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	coord := wal.NewNodeWALCoordinator(w, nil)
	coord.RegisterShard(1)

	if _, err := w.AppendSync(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("ok"),
	}); err != nil {
		t.Fatalf("initial AppendSync: %v", err)
	}

	// Inject permanent Fdatasync failure to trigger haltLocked("fsync", ...).
	fs.InjectPermanentSyncError(sim.ErrInjectedIO)

	_, err = w.AppendSync(wal.Record{
		Type:    wal.RecSaveStep,
		ShardID: 1,
		Term:    1,
		Payload: []byte("boom"),
	})
	if !errors.Is(err, wal.ErrWALHalted) {
		t.Fatalf("expected ErrWALHalted, got %v", err)
	}

	st := w.Stats()
	if !st.Halted {
		t.Fatalf("Stats.Halted = false, want true")
	}
	if st.HaltErr == "" {
		t.Fatalf("Stats.HaltErr is empty, want non-empty")
	}
	if st.FsyncErrors != 1 {
		t.Fatalf("Stats.FsyncErrors = %d, want 1", st.FsyncErrors)
	}

	// Coordinator ForgetShard on a halted WAL should log warning and increment ForgetErrors.
	coord.ForgetShard(1)
	st = w.Stats()
	if st.ForgetErrors != 1 {
		t.Fatalf("Stats.ForgetErrors = %d, want 1", st.ForgetErrors)
	}

	// Verify structured error and warning log messages were emitted.
	logs := logBuf.String()
	if !strings.Contains(logs, "wal: permanently halted on I/O error") {
		t.Fatalf("missing halt error log in: %s", logs)
	}
	if !strings.Contains(logs, "op=fsync") {
		t.Fatalf("missing op=fsync in halt log: %s", logs)
	}
	if !strings.Contains(logs, "wal: failed to forget shard") {
		t.Fatalf("missing forget shard warning log in: %s", logs)
	}
}
