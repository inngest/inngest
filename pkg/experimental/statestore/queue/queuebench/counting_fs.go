// Package queuebench provides an end-to-end benchmark and workload harness
// for pkg/statestore/queueengine.Table wired with pkg/experimental/statestore/queue/engine/cold.ODirectFIFOWheelStore,
// pkg/experimental/statestore/cold.IOPool, and either queue.LocalLog or a real segmented *wal.WAL.
package queuebench

import (
	"io"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// IOStats is a point-in-time snapshot of exact physical file I/O counters
// recorded by CountingFileStore.
type IOStats struct {
	BytesRead    int64
	BytesWritten int64
	PreadOps     int64
	PwriteOps    int64
	FdatasyncOps int64
	SyncDirOps   int64
	TruncateOps  int64
	OpenOps      int64
	RemoveOps    int64
	RenameOps    int64
}

// WriteAmplification returns BytesWritten / logicalBytes, or 0 when logicalBytes <= 0.
func (s IOStats) WriteAmplification(logicalBytes int64) float64 {
	if logicalBytes <= 0 {
		return 0
	}
	return float64(s.BytesWritten) / float64(logicalBytes)
}

// ReadAmplification returns BytesRead / logicalBytes, or 0 when logicalBytes <= 0.
func (s IOStats) ReadAmplification(logicalBytes int64) float64 {
	if logicalBytes <= 0 {
		return 0
	}
	return float64(s.BytesRead) / float64(logicalBytes)
}

// CountingFileStore wraps any sys.FileStore (such as *sys.OSFileStore or
// *sim.SimFS) and records exact physical I/O byte volumes and operation counts
// for real I/O telemetry and write/read amplification calculations.
type CountingFileStore struct {
	inner sys.FileStore

	bytesRead    atomic.Int64
	bytesWritten atomic.Int64
	preadOps     atomic.Int64
	pwriteOps    atomic.Int64
	fdatasyncOps atomic.Int64
	syncDirOps   atomic.Int64
	truncateOps  atomic.Int64
	openOps      atomic.Int64
	removeOps    atomic.Int64
	renameOps    atomic.Int64
}

var (
	_ sys.FileStore = (*CountingFileStore)(nil)
	_ sys.Locker    = (*CountingFileStore)(nil)
)

// NewCountingFileStore wraps inner with exact atomic I/O counters.
func NewCountingFileStore(inner sys.FileStore) *CountingFileStore {
	return &CountingFileStore{inner: inner}
}

// Inner returns the wrapped sys.FileStore.
func (c *CountingFileStore) Inner() sys.FileStore {
	return c.inner
}

// BytesRead returns total physical bytes read across all opened files.
func (c *CountingFileStore) BytesRead() int64 { return c.bytesRead.Load() }

// BytesWritten returns total physical bytes written across all opened files.
func (c *CountingFileStore) BytesWritten() int64 { return c.bytesWritten.Load() }

// PreadOps returns total Pread calls issued across all opened files.
func (c *CountingFileStore) PreadOps() int64 { return c.preadOps.Load() }

// PwriteOps returns total Pwrite calls issued across all opened files.
func (c *CountingFileStore) PwriteOps() int64 { return c.pwriteOps.Load() }

// FdatasyncOps returns total Fdatasync calls issued across all opened files.
func (c *CountingFileStore) FdatasyncOps() int64 { return c.fdatasyncOps.Load() }

// SyncDirOps returns total SyncDir calls issued on this FileStore.
func (c *CountingFileStore) SyncDirOps() int64 { return c.syncDirOps.Load() }

// WriteAmplification returns BytesWritten() / logicalBytes, or 0 if logicalBytes <= 0.
func (c *CountingFileStore) WriteAmplification(logicalBytes int64) float64 {
	if logicalBytes <= 0 {
		return 0
	}
	return float64(c.bytesWritten.Load()) / float64(logicalBytes)
}

// ReadAmplification returns BytesRead() / logicalBytes, or 0 if logicalBytes <= 0.
func (c *CountingFileStore) ReadAmplification(logicalBytes int64) float64 {
	if logicalBytes <= 0 {
		return 0
	}
	return float64(c.bytesRead.Load()) / float64(logicalBytes)
}

// Stats returns a point-in-time IOStats snapshot.
func (c *CountingFileStore) Stats() IOStats {
	return IOStats{
		BytesRead:    c.bytesRead.Load(),
		BytesWritten: c.bytesWritten.Load(),
		PreadOps:     c.preadOps.Load(),
		PwriteOps:    c.pwriteOps.Load(),
		FdatasyncOps: c.fdatasyncOps.Load(),
		SyncDirOps:   c.syncDirOps.Load(),
		TruncateOps:  c.truncateOps.Load(),
		OpenOps:      c.openOps.Load(),
		RemoveOps:    c.removeOps.Load(),
		RenameOps:    c.renameOps.Load(),
	}
}

// Reset zeros all I/O counters (useful after warmup/seeding).
func (c *CountingFileStore) Reset() {
	c.bytesRead.Store(0)
	c.bytesWritten.Store(0)
	c.preadOps.Store(0)
	c.pwriteOps.Store(0)
	c.fdatasyncOps.Store(0)
	c.syncDirOps.Store(0)
	c.truncateOps.Store(0)
	c.openOps.Store(0)
	c.removeOps.Store(0)
	c.renameOps.Store(0)
}

// Open implements sys.FileStore, returning a counting wrapper around the opened file.
func (c *CountingFileStore) Open(name string) (sys.File, error) {
	c.openOps.Add(1)
	f, err := c.inner.Open(name)
	if err != nil || f == nil {
		return f, err
	}
	cf := &countingFile{File: f, fs: c}
	if pa, ok := f.(sys.Preallocator); ok {
		return &countingPreallocFile{countingFile: cf, pa: pa}, nil
	}
	return cf, nil
}

// Remove implements sys.FileStore.
func (c *CountingFileStore) Remove(name string) error {
	c.removeOps.Add(1)
	return c.inner.Remove(name)
}

// Rename implements sys.FileStore.
func (c *CountingFileStore) Rename(oldName, newName string) error {
	c.renameOps.Add(1)
	return c.inner.Rename(oldName, newName)
}

// List implements sys.FileStore.
func (c *CountingFileStore) List() ([]string, error) {
	return c.inner.List()
}

// SyncDir implements sys.FileStore.
func (c *CountingFileStore) SyncDir() error {
	c.syncDirOps.Add(1)
	return c.inner.SyncDir()
}

// Lock implements sys.Locker, delegating to inner when it supports locking and
// returning a no-op closer otherwise (e.g. for sim.SimFS).
func (c *CountingFileStore) Lock(name string) (io.Closer, error) {
	if locker, ok := c.inner.(sys.Locker); ok {
		return locker.Lock(name)
	}
	return nopCloser{}, nil
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

type countingFile struct {
	sys.File
	fs *CountingFileStore
}

func (f *countingFile) Pread(p []byte, off int64) (int, error) {
	f.fs.preadOps.Add(1)
	n, err := f.File.Pread(p, off)
	if n > 0 {
		f.fs.bytesRead.Add(int64(n))
	}
	return n, err
}

func (f *countingFile) Pwrite(p []byte, off int64) (int, error) {
	f.fs.pwriteOps.Add(1)
	n, err := f.File.Pwrite(p, off)
	if n > 0 {
		f.fs.bytesWritten.Add(int64(n))
	}
	return n, err
}

func (f *countingFile) Fdatasync() error {
	f.fs.fdatasyncOps.Add(1)
	return f.File.Fdatasync()
}

func (f *countingFile) Truncate(size int64) error {
	f.fs.truncateOps.Add(1)
	return f.File.Truncate(size)
}

type countingPreallocFile struct {
	*countingFile
	pa sys.Preallocator
}

func (f *countingPreallocFile) Preallocate(size int64) error {
	return f.pa.Preallocate(size)
}
