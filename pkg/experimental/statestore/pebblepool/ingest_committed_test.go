package pebblepool

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"
)

// ingestFaultFS fails new SST files while failCreate is set, fails links while
// failLink is set, and calls onLink before each SST link.
type ingestFaultFS struct {
	vfs.FS
	failCreate atomic.Bool
	failLink   atomic.Bool
	onLink     func()
}

var errIngestFault = errors.New("injected file error")

func (f *ingestFaultFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if f.failCreate.Load() && strings.HasSuffix(name, ".sst") {
		return nil, errIngestFault
	}
	return f.FS.Create(name, category)
}

func (f *ingestFaultFS) Link(oldname, newname string) error {
	if f.onLink != nil {
		f.onLink()
	}
	if f.failLink.Load() {
		return errIngestFault
	}
	return f.FS.Link(oldname, newname)
}

func TestIngestReportsCommitted(t *testing.T) {
	const key = "k"
	open := func(t *testing.T) (*ingestFaultFS, *PartitionHandle) {
		t.Helper()
		fs := &ingestFaultFS{FS: vfs.NewMem()}
		pool, _ := openTestPool(t, ClassQueue, 1, fs, "")
		t.Cleanup(func() { fs.failCreate.Store(false) })
		h, err := pool.DBForGroup(1).CreatePartition(context.Background(), 1, 10, 1)
		require.NoError(t, err)
		t.Cleanup(func() { _ = h.Close() })
		// Flush partition creation so the subsequent Apply creates a genuine
		// memtable overlap rather than triggering P0-1's pre-ingest creation flush.
		require.NoError(t, pool.DBForGroup(1).Flush())
		// the overlap with the memtable makes the ingest flush after the commit.
		require.NoError(t, h.Apply(func(w *PartitionWriter) error {
			return w.Set([]byte(key), []byte("old"))
		}, PartitionMeta{}, 0))
		return fs, h
	}
	entries := func() EntryIterator {
		return NewSliceEntryIterator([]Entry{{Key: []byte(key), Value: []byte("new")}})
	}
	requireValue := func(t *testing.T, h *PartitionHandle, want string) {
		t.Helper()
		v, ok, err := h.Get([]byte(key))
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, want, string(v))
	}

	t.Run("no error", func(t *testing.T) {
		_, h := open(t)
		stats, err := h.IngestSortedSST(context.Background(), entries(), IngestOptions{})
		require.NoError(t, err)
		require.True(t, stats.Committed)
		requireValue(t, h, "new")
	})
	t.Run("flush fails after the commit", func(t *testing.T) {
		fs, h := open(t)
		stats, err := h.IngestSortedSST(context.Background(), entries(), IngestOptions{
			PostBuildExcludeKeys: func() [][]byte {
				fs.failCreate.Store(true)
				return nil
			},
		})
		require.Error(t, err)
		require.True(t, stats.Committed)
		requireValue(t, h, "new")
	})
	t.Run("context canceled during the commit", func(t *testing.T) {
		fs, h := open(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fs.onLink = cancel
		stats, err := h.IngestSortedSST(ctx, entries(), IngestOptions{})
		require.NoError(t, err)
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.True(t, stats.Committed)
		requireValue(t, h, "new")
	})
	t.Run("context canceled before the commit", func(t *testing.T) {
		_, h := open(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stats, err := h.IngestSortedSST(ctx, entries(), IngestOptions{
			PostBuildExcludeKeys: func() [][]byte {
				cancel()
				return nil
			},
		})
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, stats.Committed)
		requireValue(t, h, "old")
	})
	t.Run("link fails", func(t *testing.T) {
		fs, h := open(t)
		stats, err := h.IngestSortedSST(context.Background(), entries(), IngestOptions{
			PostBuildExcludeKeys: func() [][]byte {
				// a failed link falls back to a copy, so both must fail.
				fs.failLink.Store(true)
				fs.failCreate.Store(true)
				return nil
			},
		})
		require.Error(t, err)
		require.False(t, stats.Committed)
		requireValue(t, h, "old")
	})
	t.Run("memory pool", func(t *testing.T) {
		mp, err := NewMemPool(ClassQueue, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = mp.Close() }()
		h, err := mp.CreatePartition(context.Background(), 1, 10, 1)
		require.NoError(t, err)
		defer func() { _ = h.Close() }()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stats, err := h.IngestSortedSST(ctx, entries(), IngestOptions{
			PostBuildExcludeKeys: func() [][]byte {
				cancel()
				return nil
			},
		})
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, stats.Committed)
		stats, err = h.IngestSortedSST(context.Background(), entries(), IngestOptions{})
		require.NoError(t, err)
		require.True(t, stats.Committed)
	})
}
