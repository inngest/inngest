package sys_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type logCaptureHandler struct {
	mu      sync.Mutex
	records []capturedLog
}

func (h *logCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *logCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLog{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *logCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logCaptureHandler) WithGroup(string) slog.Handler      { return h }

func (h *logCaptureHandler) last(t *testing.T) capturedLog {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.NotEmpty(t, h.records)
	return h.records[len(h.records)-1]
}

func (h *logCaptureHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.records)
}

func captureLogs(t *testing.T) *logCaptureHandler {
	t.Helper()
	h := &logCaptureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

type fakeSizeFS struct {
	*sim.SimFS
	sizes map[string]int64
}

type fakeSizeFile struct {
	sys.File
	size int64
}

func (f fakeSizeFile) Size() (int64, error) { return f.size, nil }

func (fs *fakeSizeFS) Open(name string) (sys.File, error) {
	f, err := fs.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	if sz, ok := fs.sizes[name]; ok {
		return fakeSizeFile{File: f, size: sz}, nil
	}
	return f, nil
}

func writeFile(t *testing.T, fs sys.FileStore, name string, data []byte) {
	t.Helper()
	f, err := fs.Open(name)
	require.NoError(t, err)
	if len(data) > 0 {
		_, err = f.Pwrite(data, 0)
		require.NoError(t, err)
	}
	require.NoError(t, f.Fdatasync())
	require.NoError(t, f.Close())
	require.NoError(t, fs.SyncDir())
}

func TestQuarantineFilesEmptyIsNoOp(t *testing.T) {
	logs := captureLogs(t)
	now := time.Unix(1_700_000_000, 0)

	dir := t.TempDir()
	osFS, err := sys.NewOSFileStore(dir)
	require.NoError(t, err)
	require.NoError(t, sys.QuarantineFiles(osFS, nil, "coldqueue", 1, now, slog.LevelWarn))
	_, err = os.Stat(filepath.Join(dir, sys.QuarantineDir))
	require.ErrorIs(t, err, os.ErrNotExist)

	simFS := sim.NewSimFS(sim.NewRand(1))
	require.NoError(t, sys.QuarantineFiles(simFS, []string{}, "coldqueue", 1, now, slog.LevelWarn))
	require.Equal(t, 0, logs.count())
}

func TestQuarantineFilesOSFileStore(t *testing.T) {
	logs := captureLogs(t)
	dir := t.TempDir()
	osFS, err := sys.NewOSFileStore(dir)
	require.NoError(t, err)

	writeFile(t, osFS, "qblk-000001.dat", []byte("block-1-data"))
	writeFile(t, osFS, "qblk-000002.dat", []byte("block-2-data"))
	writeFile(t, osFS, "keep.marker", []byte("keep-me"))

	now := time.Unix(1_700_000_100, 0)
	require.NoError(t, sys.QuarantineFiles(osFS, []string{"qblk-000001.dat", "qblk-000002.dat"}, "coldqueue", 42, now, slog.LevelWarn, "shard", uint32(7)))

	// Only keep.marker remains in store root.
	rootFiles, err := osFS.List()
	require.NoError(t, err)
	require.Equal(t, []string{"keep.marker"}, rootFiles)

	// Quarantined files live under quarantine/coldqueue-42-1700000100/.
	entry1 := "coldqueue-42-1700000100"
	got1, err := os.ReadFile(filepath.Join(dir, sys.QuarantineDir, entry1, "qblk-000001.dat"))
	require.NoError(t, err)
	require.Equal(t, []byte("block-1-data"), got1)
	got2, err := os.ReadFile(filepath.Join(dir, sys.QuarantineDir, entry1, "qblk-000002.dat"))
	require.NoError(t, err)
	require.Equal(t, []byte("block-2-data"), got2)

	rec := logs.last(t)
	require.Equal(t, slog.LevelWarn, rec.level)
	require.Equal(t, "statestore: local data ahead of the WAL is moved to quarantine", rec.msg)
	require.Equal(t, entry1, rec.attrs["entry"])
	require.Equal(t, int64(24), rec.attrs["bytes"])
	require.Equal(t, uint64(7), rec.attrs["shard"])

	// Collision suffix -1 and -2 when quarantining again at the same lsn and unix second.
	writeFile(t, osFS, "qblk-000003.dat", []byte("b3"))
	require.NoError(t, sys.QuarantineFiles(osFS, []string{"qblk-000003.dat"}, "coldqueue", 42, now, slog.LevelInfo))
	rec2 := logs.last(t)
	require.Equal(t, entry1+"-1", rec2.attrs["entry"])
	_, err = os.Stat(filepath.Join(dir, sys.QuarantineDir, entry1+"-1", "qblk-000003.dat"))
	require.NoError(t, err)

	writeFile(t, osFS, "qblk-000004.dat", []byte("b4"))
	require.NoError(t, sys.QuarantineFiles(osFS, []string{"qblk-000004.dat"}, "coldqueue", 42, now, slog.LevelInfo))
	rec3 := logs.last(t)
	require.Equal(t, entry1+"-2", rec3.attrs["entry"])
	_, err = os.Stat(filepath.Join(dir, sys.QuarantineDir, entry1+"-2", "qblk-000004.dat"))
	require.NoError(t, err)
}

func TestQuarantineFilesOSFileStoreCapAndOverCap(t *testing.T) {
	logs := captureLogs(t)
	dir := t.TempDir()
	osFS, err := sys.NewOSFileStore(dir)
	require.NoError(t, err)

	createSparse := func(name string, sz int64) {
		t.Helper()
		f, err := osFS.Open(name)
		require.NoError(t, err)
		require.NoError(t, f.Truncate(sz))
		require.NoError(t, f.Close())
	}

	// 1. Over-cap group is deleted directly and logged at error level.
	createSparse("qblk-000001.dat", sys.QuarantineMaxBytes/2+10)
	createSparse("qblk-000002.dat", sys.QuarantineMaxBytes/2+10)
	writeFile(t, osFS, "keep.marker", []byte("ok"))

	require.NoError(t, sys.QuarantineFiles(osFS, []string{"qblk-000001.dat", "qblk-000002.dat"}, "coldqueue", 5, time.Unix(1_700_000_000, 0), slog.LevelInfo, "cause", "ahead"))
	rootFiles, err := osFS.List()
	require.NoError(t, err)
	require.Equal(t, []string{"keep.marker"}, rootFiles)
	_, err = os.Stat(filepath.Join(dir, sys.QuarantineDir))
	require.ErrorIs(t, err, os.ErrNotExist)
	overRec := logs.last(t)
	require.Equal(t, slog.LevelError, overRec.level)
	require.Equal(t, "statestore: local data ahead of the WAL is above the quarantine cap and is deleted", overRec.msg)
	require.Equal(t, sys.QuarantineMaxBytes+20, overRec.attrs["bytes"])

	// 2. Newest-first cap pruning across multiple quarantined directories.
	// Create 3 entries of half-cap each at t=100, t=200, t=300; total 1.5x cap ->
	// t=100 must be evicted while t=200 and t=300 remain.
	half := sys.QuarantineMaxBytes / 2
	createSparse("qblk-000010.dat", half/2)
	createSparse("qblk-000011.dat", half/2)
	require.NoError(t, sys.QuarantineFiles(osFS, []string{"qblk-000010.dat", "qblk-000011.dat"}, "coldqueue", 1, time.Unix(1_700_000_100, 0), slog.LevelInfo))

	createSparse("qblk-000020.dat", half)
	require.NoError(t, sys.QuarantineFiles(osFS, []string{"qblk-000020.dat"}, "coldqueue", 2, time.Unix(1_700_000_200, 0), slog.LevelInfo))

	// Both t=100 and t=200 fit exactly (total == QuarantineMaxBytes).
	entries, err := os.ReadDir(filepath.Join(dir, sys.QuarantineDir))
	require.NoError(t, err)
	require.Len(t, entries, 2)

	// Add a small new entry at t=300; pushes total over cap -> oldest (t=100) evicted.
	createSparse("qblk-000030.dat", 1024)
	require.NoError(t, sys.QuarantineFiles(osFS, []string{"qblk-000030.dat"}, "coldqueue", 3, time.Unix(1_700_000_300, 0), slog.LevelInfo))

	_, err = os.Stat(filepath.Join(dir, sys.QuarantineDir, "coldqueue-1-1700000100"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(filepath.Join(dir, sys.QuarantineDir, "coldqueue-2-1700000200"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dir, sys.QuarantineDir, "coldqueue-3-1700000300"))
	require.NoError(t, err)
}

func TestQuarantineFilesSimFSAndPruning(t *testing.T) {
	logs := captureLogs(t)
	simFS := sim.NewSimFS(sim.NewRand(7))
	now := time.Unix(1_700_000_500, 0)

	writeFile(t, simFS, "qblk-000001.dat", []byte("aaa"))
	writeFile(t, simFS, "qblk-000002.dat", []byte("bbbbb"))
	writeFile(t, simFS, "coldqueue.install.inprogress", []byte("marker"))

	require.NoError(t, sys.QuarantineFiles(simFS, []string{"qblk-000001.dat", "qblk-000002.dat"}, "coldqueue", 9, now, slog.LevelWarn, "shard", uint32(3)))
	names, err := simFS.List()
	require.NoError(t, err)
	require.ElementsMatch(t, []string{
		"coldqueue.install.inprogress",
		"quarantine/coldqueue-9-1700000500/qblk-000001.dat",
		"quarantine/coldqueue-9-1700000500/qblk-000002.dat",
	}, names)

	rec := logs.last(t)
	require.Equal(t, slog.LevelWarn, rec.level)
	require.Equal(t, "statestore: local data ahead of the WAL is moved to quarantine", rec.msg)
	require.Equal(t, "coldqueue-9-1700000500", rec.attrs["entry"])
	require.Equal(t, int64(8), rec.attrs["bytes"])

	// Collision suffix -1 at identical lsn & unix timestamp.
	writeFile(t, simFS, "qblk-000003.dat", []byte("ccc"))
	require.NoError(t, sys.QuarantineFiles(simFS, []string{"qblk-000003.dat"}, "coldqueue", 9, now, slog.LevelInfo))
	names, err = simFS.List()
	require.NoError(t, err)
	require.Contains(t, names, "quarantine/coldqueue-9-1700000500-1/qblk-000003.dat")
}

func TestQuarantineFilesSimFSCapAndOverCap(t *testing.T) {
	logs := captureLogs(t)
	simFS := sim.NewSimFS(sim.NewRand(8))
	now := time.Unix(1_700_000_500, 0)

	// Pre-populate two multi-file quarantined entries + files to quarantine.
	for _, n := range []string{
		"quarantine/coldqueue-1-100/qblk-000001.dat",
		"quarantine/coldqueue-1-100/qblk-000002.dat",
		"quarantine/coldqueue-2-200/qblk-000001.dat",
		"qblk-000010.dat",
		"qblk-000011.dat",
		"big-1.dat",
		"big-2.dat",
	} {
		writeFile(t, simFS, n, []byte("x"))
	}

	fs := &fakeSizeFS{
		SimFS: simFS,
		sizes: map[string]int64{
			"big-1.dat":                                  sys.QuarantineMaxBytes/2 + 1,
			"big-2.dat":                                  sys.QuarantineMaxBytes / 2,
			"qblk-000010.dat":                            50,
			"qblk-000011.dat":                            50,
			"quarantine/coldqueue-3-1700000500/qblk-000010.dat": 50,
			"quarantine/coldqueue-3-1700000500/qblk-000011.dat": 50,
			"quarantine/coldqueue-2-200/qblk-000001.dat":        sys.QuarantineMaxBytes - 50,
			"quarantine/coldqueue-1-100/qblk-000001.dat":        20,
			"quarantine/coldqueue-1-100/qblk-000002.dat":        20,
		},
	}

	// Over-cap pair is deleted instead of moved.
	require.NoError(t, sys.QuarantineFiles(fs, []string{"big-1.dat", "big-2.dat"}, "coldqueue", 99, now, slog.LevelInfo))
	names, err := simFS.List()
	require.NoError(t, err)
	require.NotContains(t, names, "big-1.dat")
	require.NotContains(t, names, "big-2.dat")
	overRec := logs.last(t)
	require.Equal(t, slog.LevelError, overRec.level)
	require.Equal(t, sys.QuarantineMaxBytes+1, overRec.attrs["bytes"])

	// Under-cap pair moves to quarantine; mid entry (t=200, size cap-50) exceeds
	// cap with new entry (100 bytes) and is evicted, while old entry (t=100, 40 bytes)
	// still fits and is kept.
	require.NoError(t, sys.QuarantineFiles(fs, []string{"qblk-000010.dat", "qblk-000011.dat"}, "coldqueue", 3, now, slog.LevelInfo))
	names, err = simFS.List()
	require.NoError(t, err)
	require.Contains(t, names, "quarantine/coldqueue-3-1700000500/qblk-000010.dat")
	require.Contains(t, names, "quarantine/coldqueue-3-1700000500/qblk-000011.dat")
	require.NotContains(t, names, "quarantine/coldqueue-2-200/qblk-000001.dat")
	require.Contains(t, names, "quarantine/coldqueue-1-100/qblk-000001.dat")
	require.Contains(t, names, "quarantine/coldqueue-1-100/qblk-000002.dat")
}

func TestCompareQuarantineEntriesNewestFirst(t *testing.T) {
	entries := []string{
		"coldidx-99-1699999999",
		"coldidx-100-1700000000",
		"coldidx-100-1700000000-1",
		"coldidx-100-1700000000-2",
		"coldidx-101-1700000500",
		"coldidx-101-1700000500-1",
	}
	slices.SortFunc(entries, sys.CompareQuarantineEntriesNewestFirst)
	require.Equal(t, []string{
		"coldidx-101-1700000500-1",
		"coldidx-101-1700000500",
		"coldidx-100-1700000000-2",
		"coldidx-100-1700000000-1",
		"coldidx-100-1700000000",
		"coldidx-99-1699999999",
	}, entries)
}

type failRemoveFS struct {
	*fakeSizeFS
	failRemove map[string]error
	attempts   map[string]int
}

func (f *failRemoveFS) Remove(name string) error {
	f.attempts[name]++
	if err, ok := f.failRemove[name]; ok {
		return err
	}
	return f.fakeSizeFS.Remove(name)
}

func TestQuarantineEvictionSkipsFailedRemoveWithoutSpinning(t *testing.T) {
	logs := captureLogs(t)
	simFS := sim.NewSimFS(sim.NewRand(19))
	now := time.Unix(1_700_000_900, 0)

	for _, n := range []string{
		"quarantine/coldqueue-1-100/old1.dat",
		"quarantine/coldqueue-2-200/old2.dat",
		"new.dat",
	} {
		writeFile(t, simFS, n, []byte("x"))
	}

	fs := &failRemoveFS{
		fakeSizeFS: &fakeSizeFS{
			SimFS: simFS,
			sizes: map[string]int64{
				"new.dat":                                        sys.QuarantineMaxBytes / 2,
				"quarantine/coldqueue-3-1700000900/new.dat":      sys.QuarantineMaxBytes / 2,
				"quarantine/coldqueue-2-200/old2.dat":            sys.QuarantineMaxBytes/2 + 100,
				"quarantine/coldqueue-1-100/old1.dat":            sys.QuarantineMaxBytes/2 + 100,
			},
		},
		failRemove: map[string]error{
			"quarantine/coldqueue-2-200/old2.dat": os.ErrPermission,
		},
		attempts: make(map[string]int),
	}

	// Eviction of old2.dat fails with EACCES: QuarantineFiles MUST log a warning,
	// skip old2.dat without spinning, and still evict old1.dat cleanly!
	require.NoError(t, sys.QuarantineFiles(fs, []string{"new.dat"}, "coldqueue", 3, now, slog.LevelInfo))
	require.Equal(t, 1, fs.attempts["quarantine/coldqueue-2-200/old2.dat"])
	require.Equal(t, 1, fs.attempts["quarantine/coldqueue-1-100/old1.dat"])

	names, err := simFS.List()
	require.NoError(t, err)
	require.Contains(t, names, "quarantine/coldqueue-3-1700000900/new.dat")
	require.Contains(t, names, "quarantine/coldqueue-2-200/old2.dat")
	require.NotContains(t, names, "quarantine/coldqueue-1-100/old1.dat")
	require.GreaterOrEqual(t, logs.count(), 2)
}
