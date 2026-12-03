package cluster

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

// fixQuarantineLog keeps the log records that mention data ahead of the WAL.
type fixQuarantineLog struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *fixQuarantineLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *fixQuarantineLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *fixQuarantineLog) WithGroup(string) slog.Handler            { return h }

func (h *fixQuarantineLog) Handle(_ context.Context, r slog.Record) error {
	if !strings.Contains(r.Message, "ahead of the WAL") {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, r.Clone())
	return nil
}

// last returns the level and the attributes of the last alert.
func (h *fixQuarantineLog) last(t *testing.T) (slog.Level, map[string]any) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	require.NotEmpty(t, h.recs, "no alert was logged")
	r := h.recs[len(h.recs)-1]
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	return r.Level, attrs
}

func captureFixQuarantineLog(t *testing.T) *fixQuarantineLog {
	h := &fixQuarantineLog{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

// fixQuarantineFollower returns a follower whose idem.snap is at LSN 2 and
// contains key K.
func fixQuarantineFollower(t *testing.T, clk *sim.SimClock, walFS, snapFS *sim.SimFS) (*IdemStore, *wal.NodeWALCoordinator) {
	t.Helper()
	recs := fixIdemPrimaryRecs(t, clk, []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
	}, nil)
	f, coord := openFixIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
	require.NoError(t, f.ReclaimWAL())
	return f, coord
}

func requireFixQuarantined(t *testing.T, s *IdemStore, snapFS sys.FileStore) {
	t.Helper()
	require.True(t, s.NeedsCatchup())
	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, sys.QuarantineDir+"/idem.snap-2-1700000000")
	require.Contains(t, names, "install.inprogress")
	s.Unfence(0)
	_, st, err := s.LookupContext(context.Background(), "acct", "K")
	require.NoError(t, err)
	require.Equal(t, IdemClaimNotFound, st)
}

// the node stops after the RecShardReset of an unmount and before idem.snap
// is removed.  the reset explains the gap, so the alert is at info level.
// the marker keeps NeedsCatchup across a restart until a catchup Restore.
func TestFixQuarantineIdemResetCauseLogsInfo(t *testing.T) {
	logs := captureFixQuarantineLog(t)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := fixQuarantineFollower(t, clk, walFS, snapFS)
	_ = f.Close()
	require.NoError(t, coord.WAL().AppendShardReset(fixIdemShard, 0, 0, 0))
	_ = coord.Close()
	walFS.Crash(sim.PowerLossDropAll)
	snapFS.Crash(sim.PowerLossDropAll)

	f2, coord2 := openFixIdemFollower(t, clk, walFS, snapFS)
	requireFixQuarantined(t, f2, snapFS)
	level, attrs := logs.last(t)
	require.Equal(t, slog.LevelInfo, level)
	require.Equal(t, "reset", attrs["cause"])
	require.Equal(t, uint64(fixIdemShard), attrs["shard_id"])
	require.Equal(t, uint64(2), attrs["snapshot_lsn"])
	require.Equal(t, uint64(0), attrs["wal_durable_lsn"])
	require.Positive(t, attrs["bytes"])
	_ = f2.Close()
	_ = coord2.Close()

	f3, coord3 := openFixIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f3.Close()
		_ = coord3.Close()
	}()
	require.True(t, f3.NeedsCatchup())
	require.NoError(t, f3.Restore(nil, 1, 0, 0))
	require.False(t, f3.NeedsCatchup())
	names, err := snapFS.List()
	require.NoError(t, err)
	require.NotContains(t, names, "install.inprogress")
}

// the WAL directory is lost.  idem.snap has records and the WAL has no state
// for the shard, so the alert is at error level.
func TestFixQuarantineIdemWALLostLogsError(t *testing.T) {
	logs := captureFixQuarantineLog(t)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := fixQuarantineFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	_ = f.Close()
	_ = coord.Close()

	f2, coord2 := openFixIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(4)), snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	requireFixQuarantined(t, f2, snapFS)
	level, attrs := logs.last(t)
	require.Equal(t, slog.LevelError, level)
	require.Equal(t, "wal_lost_or_damaged", attrs["cause"])
	require.Equal(t, false, attrs["fork"])
}

// a bounded rebuild after a truncate finds idem.snap above the WAL tip.  the
// alert is at error level with fork=true.
func TestFixQuarantineIdemTruncateLogsFork(t *testing.T) {
	logs := captureFixQuarantineLog(t)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := fixQuarantineFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	require.NoError(t, f.wal.AppendShardReset(fixIdemShard, 1, 1, 0))
	require.ErrorIs(t, f.RebuildFromWAL(1), ErrNeedCatchup)
	requireFixQuarantined(t, f, snapFS)
	level, attrs := logs.last(t)
	require.Equal(t, slog.LevelError, level)
	require.Equal(t, "truncate", attrs["cause"])
	require.Equal(t, true, attrs["fork"])
}

// fixQuarantineNoRenameFS fails every move into the quarantine directory.
type fixQuarantineNoRenameFS struct {
	*sim.SimFS
}

func (f fixQuarantineNoRenameFS) Rename(oldName, newName string) error {
	if strings.HasPrefix(newName, sys.QuarantineDir+"/") {
		return errors.New("crash before rename")
	}
	return f.SimFS.Rename(oldName, newName)
}

// the process stops after the marker is durable and before the rename.  the
// next open finishes the quarantine and never loads idem.snap.
func TestFixQuarantineIdemCrashBetweenMarkerAndRename(t *testing.T) {
	logs := captureFixQuarantineLog(t)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := fixQuarantineFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	_ = f.Close()
	_ = coord.Close()

	walFS := sim.NewSimFS(sim.NewRand(4))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord = wal.NewNodeWALCoordinator(w, clk)
	_, err = NewIdemStore(IdemStoreConfig{
		ShardID:        fixIdemShard,
		Clock:          clk,
		WALCoord:       coord,
		SnapFS:         fixQuarantineNoRenameFS{SimFS: snapFS},
		CommitTracking: true,
		StartFenced:    true,
	})
	require.Error(t, err)
	_ = coord.Close()
	snapFS.Crash(sim.PowerLossDropAll)
	walFS.Crash(sim.PowerLossDropAll)
	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, "install.inprogress")
	require.Contains(t, names, idemSnapFilename)

	f2, coord2 := openFixIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	requireFixQuarantined(t, f2, snapFS)
	level, _ := logs.last(t)
	require.Equal(t, slog.LevelError, level)
}

// fixQuarantineSizeFS reports the sizes in sizes instead of the real size.
type fixQuarantineSizeFS struct {
	*sim.SimFS
	sizes map[string]int64
}

func (f fixQuarantineSizeFS) Open(name string) (sys.File, error) {
	file, err := f.SimFS.Open(name)
	if sz, ok := f.sizes[name]; ok && err == nil {
		return fixQuarantineSizeFile{
			File: file,
			size: sz,
		}, nil
	}
	return file, err
}

type fixQuarantineSizeFile struct {
	sys.File
	size int64
}

func (f fixQuarantineSizeFile) Size() (int64, error) { return f.size, nil }

// a file above the byte cap is deleted and not moved.  a move that takes the
// directory above the cap deletes the oldest entries first.
func TestFixQuarantineOversizeDeletesAndEvictsOldest(t *testing.T) {
	logs := captureFixQuarantineLog(t)
	now := time.Unix(1_700_000_000, 0)
	simFS := sim.NewSimFS(sim.NewRand(5))
	for _, name := range []string{"big", "quarantine/a-1-100", "quarantine/b-1-200", "small"} {
		f, err := simFS.Open(name)
		require.NoError(t, err)
		_, err = f.Pwrite([]byte("x"), 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	fs := fixQuarantineSizeFS{
		SimFS: simFS,
		sizes: map[string]int64{
			"big":                           sys.QuarantineMaxBytes + 1,
			"quarantine/a-1-100":            sys.QuarantineMaxBytes / 2,
			"quarantine/b-1-200":            sys.QuarantineMaxBytes / 2,
			"small":                         10,
			"quarantine/small-7-1700000000": 10,
		},
	}

	require.NoError(t, sys.QuarantineFile(fs, "big", 9, now, slog.LevelInfo, "cause", "reset"))
	names, err := simFS.List()
	require.NoError(t, err)
	require.NotContains(t, names, "big")
	require.NotContains(t, names, "quarantine/big-9-1700000000")
	level, attrs := logs.last(t)
	require.Equal(t, slog.LevelError, level)
	require.Equal(t, sys.QuarantineMaxBytes+1, attrs["bytes"])

	require.NoError(t, sys.QuarantineFile(fs, "small", 7, now, slog.LevelInfo, "cause", "reset"))
	names, err = simFS.List()
	require.NoError(t, err)
	require.NotContains(t, names, "quarantine/a-1-100")
	require.Contains(t, names, "quarantine/b-1-200")
	require.Contains(t, names, "quarantine/small-7-1700000000")
}

// an entry that does not fit below the byte cap is deleted, and an older
// entry that still fits is kept.
func TestFixQuarantineEvictionKeepsOlderEntryThatFits(t *testing.T) {
	captureFixQuarantineLog(t)
	now := time.Unix(1_700_000_000, 0)
	simFS := sim.NewSimFS(sim.NewRand(6))
	for _, name := range []string{"new", "quarantine/mid-1-200", "quarantine/old-1-100"} {
		f, err := simFS.Open(name)
		require.NoError(t, err)
		_, err = f.Pwrite([]byte("x"), 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	fs := fixQuarantineSizeFS{
		SimFS: simFS,
		sizes: map[string]int64{
			"new":                         10,
			"quarantine/new-3-1700000000": 10,
			"quarantine/mid-1-200":        sys.QuarantineMaxBytes - 5,
			"quarantine/old-1-100":        10,
		},
	}

	require.NoError(t, sys.QuarantineFile(fs, "new", 3, now, slog.LevelInfo, "cause", "reset"))
	names, err := simFS.List()
	require.NoError(t, err)
	require.Contains(t, names, "quarantine/new-3-1700000000")
	require.NotContains(t, names, "quarantine/mid-1-200")
	require.Contains(t, names, "quarantine/old-1-100")
}

// an idem replica that quarantined reports NeedsCatchup.  it is the only
// live in-sync member, and the controller does not elect it, so the shard
// stays without a primary.
func TestFixQuarantineReplicaIsNotElected(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := fixQuarantineFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	_ = f.Close()
	_ = coord.Close()
	f, coord = openFixIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(4)), snapFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()

	memCoord := NewMemCoordinator(clk)
	defer func() { _ = memCoord.Close() }()
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     fixIdemShard,
		Kind:        ShardKindIdem,
		NodeID:      "n1",
		BootID:      "b1",
		SelfAddr:    "n1:9000",
		Clock:       clk,
		WALCoord:    coord,
		Coordinator: memCoord,
		IdemStore:   f,
	})
	require.NoError(t, err)
	defer rep.Stop()
	sr := rep.BuildReport()
	require.True(t, sr.NeedsCatchup)

	tbl := &Table{
		Nodes: map[string]NodeRow{
			"n1": {
				ID:     "n1",
				BootID: "b1",
			},
			"n2": {
				ID:     "n2",
				BootID: "b2",
			},
		},
	}
	shard := ShardRow{
		ShardID:  fixIdemShard,
		Kind:     ShardKindIdem,
		Term:     1,
		Primary:  "n2",
		Replicas: []string{"n1", "n2"},
		InSync:   []string{"n1", "n2"},
	}
	reports := map[string]NodeReportState{
		"n1": {
			Report: NodeReport{
				NodeID: "n1",
				BootID: "b1",
				Shards: map[uint32]ShardReport{
					fixIdemShard: sr,
				},
			},
			ReceivedMono: clk.MonoNow(),
		},
	}
	ctrl := NewController(memCoord, ControllerConfig{Clock: clk})
	_, found := ctrl.SelectElectCandidate(tbl, shard, reports, clk.MonoNow())
	require.False(t, found, "a replica that quarantined its data must not be elected")

	sr.NeedsCatchup = false
	reports["n1"].Report.Shards[fixIdemShard] = sr
	cand, found := ctrl.SelectElectCandidate(tbl, shard, reports, clk.MonoNow())
	require.True(t, found)
	require.Equal(t, "n1", cand.NodeID)
}
