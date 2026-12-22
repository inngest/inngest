package cluster

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// quarantineLog keeps the log records that mention data ahead of the WAL.
type quarantineLog struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *quarantineLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *quarantineLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *quarantineLog) WithGroup(string) slog.Handler            { return h }

func (h *quarantineLog) Handle(_ context.Context, r slog.Record) error {
	if !strings.Contains(r.Message, "ahead of the WAL") {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, r.Clone())
	return nil
}

// last returns the level and the attributes of the last alert.
func (h *quarantineLog) last(t *testing.T) (slog.Level, map[string]any) {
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

func captureQuarantineLog(t *testing.T) *quarantineLog {
	h := &quarantineLog{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

// quarantineFollower returns a follower whose idem.snap is at LSN 2 and
// contains key K.
func quarantineFollower(t *testing.T, clk *sim.SimClock, walFS, snapFS *sim.SimFS) (*IdemStore, *wal.NodeWALCoordinator) {
	t.Helper()
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
	}, nil)
	f, coord := openIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
	require.NoError(t, f.ReclaimWAL())
	return f, coord
}

func requireQuarantined(t *testing.T, s *IdemStore, snapFS sys.FileStore) {
	t.Helper()
	require.True(t, s.NeedsCatchup())
	require.True(t, s.IsFenced())
	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, sys.QuarantineDir+"/idem.snap-2-1700000000")
	require.Contains(t, names, "install.inprogress")
	// Unfence must refuse to clear fenced while NeedsCatchup is latched, and
	// the quarantined key K must not exist in the in-memory store.
	s.Unfence(0)
	require.True(t, s.IsFenced())
	_, _, err = s.LookupContext(context.Background(), "acct", "K")
	require.ErrorIs(t, err, engine.ErrFenced)
	st := &s.stripes[idemStripeIndex("acct", "K")]
	st.mu.RLock()
	_, found := st.entries[idemMapKey{accountID: "acct", key: "K"}]
	st.mu.RUnlock()
	require.False(t, found)
	require.Zero(t, s.overlayCount.Load())
}

func requireKeptIdemSnapshot(t *testing.T, s *IdemStore, snapFS sys.FileStore) {
	t.Helper()
	require.True(t, s.NeedsCatchup())
	require.True(t, s.IsFenced())
	require.NotNil(t, s.Runtime().KeptData())
	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, idemSnapFilename)
	require.Contains(t, names, "kept.json")
	require.Contains(t, names, "install.inprogress")
	// Unfence must refuse to clear fenced while NeedsCatchup is latched, and
	// the kept key K must not be loaded into the in-memory store.
	s.Unfence(0)
	require.True(t, s.IsFenced())
	_, _, err = s.LookupContext(context.Background(), "acct", "K")
	require.ErrorIs(t, err, engine.ErrFenced)
	st := &s.stripes[idemStripeIndex("acct", "K")]
	st.mu.RLock()
	_, found := st.entries[idemMapKey{accountID: "acct", key: "K"}]
	st.mu.RUnlock()
	require.False(t, found)
	require.Zero(t, s.overlayCount.Load())
}

// The node stops after the RecShardReset of an unmount and before idem.snap
// is removed. With keep-data-at-recovery, startup preserves idem.snap and
// writes kept.json until a snapshot Restore arrives (which wipes and clears
// kept.json and install.inprogress).
func TestQuarantineIdemResetCauseLogsInfo(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := quarantineFollower(t, clk, walFS, snapFS)
	_ = f.Close()
	require.NoError(t, coord.WAL().AppendShardReset(idemTestShard, 0, 0, 0))
	_ = coord.Close()
	walFS.Crash(sim.PowerLossDropAll)
	snapFS.Crash(sim.PowerLossDropAll)

	f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
	requireKeptIdemSnapshot(t, f2, snapFS)
	kept := f2.Runtime().KeptData()
	require.Equal(t, uint64(2), kept.CheckpointLSN)
	require.Equal(t, uint64(0), kept.DurableLSN)
	_ = f2.Close()
	_ = coord2.Close()

	f3, coord3 := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f3.Close()
		_ = coord3.Close()
	}()
	require.True(t, f3.NeedsCatchup())
	require.NotNil(t, f3.Runtime().KeptData())
	require.NoError(t, f3.Restore(nil, 1, 0, 0))
	require.False(t, f3.NeedsCatchup())
	require.Nil(t, f3.Runtime().KeptData())
	f3.Unfence(1)
	require.False(t, f3.IsFenced())
	_, st, err := f3.LookupContext(context.Background(), "acct", "K")
	require.NoError(t, err)
	require.Equal(t, IdemClaimNotFound, st)
	names, err := snapFS.List()
	require.NoError(t, err)
	require.NotContains(t, names, "install.inprogress")
	require.NotContains(t, names, "kept.json")
	require.NotContains(t, names, "wipe.started")
}

// The WAL directory is lost while idem.snap has records. Startup keeps
// idem.snap intact (without moving it to quarantine) until an install starts;
// if wipe.started is present (interrupted install), recovery quarantines it.
func TestQuarantineIdemWALLostLogsError(t *testing.T) {
	logs := captureQuarantineLog(t)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := quarantineFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	_ = f.Close()
	_ = coord.Close()

	f2, coord2 := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(4)), snapFS)
	requireKeptIdemSnapshot(t, f2, snapFS)
	kept := f2.Runtime().KeptData()
	require.Equal(t, uint64(2), kept.CheckpointLSN)
	require.Equal(t, uint64(0), kept.DurableLSN)
	_ = f2.Close()
	_ = coord2.Close()

	// When wipe.started is on disk (partial install), recovery must NOT keep
	// idem.snap and must quarantine/wipe it and log error-level WAL loss.
	require.NoError(t, installmarker.Remove(snapFS))
	require.NoError(t, installmarker.WriteNamed(snapFS, "wipe.started"))
	f3, coord3 := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(4)), snapFS)
	defer func() {
		_ = f3.Close()
		_ = coord3.Close()
	}()
	requireQuarantined(t, f3, snapFS)
	require.Nil(t, f3.Runtime().KeptData())
	level, attrs := logs.last(t)
	require.Equal(t, slog.LevelError, level)
	require.Equal(t, "wal_lost_or_damaged", attrs["cause"])
	require.Equal(t, false, attrs["fork"])
}

// a bounded rebuild after a truncate finds idem.snap above the WAL tip.  the
// alert is at error level with fork=true.
func TestQuarantineIdemTruncateLogsFork(t *testing.T) {
	logs := captureQuarantineLog(t)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := quarantineFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	require.NoError(t, f.wal.AppendShardReset(idemTestShard, 1, 1, 0))
	require.ErrorIs(t, f.RebuildFromWAL(1), ErrNeedCatchup)
	requireQuarantined(t, f, snapFS)
	level, attrs := logs.last(t)
	require.Equal(t, slog.LevelError, level)
	require.Equal(t, "truncate", attrs["cause"])
	require.Equal(t, true, attrs["fork"])
}

// Regression test for P1-3: idemMarkerEngine.KeptSummary() must be strictly
// read-only and never promote or delete idem.snap.tmp on disk.
func TestIdemKeptSummaryReadOnlyLeavesSnapTmpUntouched(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(31))
	snapFS := sim.NewSimFS(sim.NewRand(32))

	f, coord := quarantineFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()

	// Write an explicit idem.snap.tmp alongside idem.snap and clear lastSnapLSN
	// so KeptSummary must inspect snapFS directly.
	tmpPayload := []byte("stale-partial-idem-snap-tmp-content")
	tf, err := snapFS.Open(idemSnapTmpFilename)
	require.NoError(t, err)
	_, err = tf.Pwrite(tmpPayload, 0)
	require.NoError(t, err)
	require.NoError(t, tf.Fdatasync())
	require.NoError(t, tf.Close())
	require.NoError(t, snapFS.SyncDir())

	f.lastSnapLSN = 0
	eng := &idemMarkerEngine{idemShardEngine: &idemShardEngine{store: f}}
	gotLSN, parts := eng.KeptSummary()
	require.Equal(t, uint64(2), gotLSN)
	require.Nil(t, parts)

	// idem.snap.tmp MUST still exist untouched on disk!
	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, idemSnapTmpFilename)
	require.Contains(t, names, idemSnapFilename)

	checkF, err := snapFS.Open(idemSnapTmpFilename)
	require.NoError(t, err)
	gotTmp := make([]byte, len(tmpPayload))
	n, err := checkF.Pread(gotTmp, 0)
	require.NoError(t, err)
	require.NoError(t, checkF.Close())
	require.Equal(t, len(tmpPayload), n)
	require.Equal(t, tmpPayload, gotTmp)
}

// quarantineNoRenameFS fails every move into the quarantine directory.
type quarantineNoRenameFS struct {
	*sim.SimFS
}

func (f quarantineNoRenameFS) Rename(oldName, newName string) error {
	if strings.HasPrefix(newName, sys.QuarantineDir+"/") {
		return errors.New("crash before rename")
	}
	return f.SimFS.Rename(oldName, newName)
}

// The process stops after the quarantine marker is durable (with wipe.started
// indicating a wipe/quarantine is in progress) and before the rename. The next
// open finishes the quarantine and never loads idem.snap.
func TestQuarantineIdemCrashBetweenMarkerAndRename(t *testing.T) {
	logs := captureQuarantineLog(t)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := quarantineFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	_ = f.Close()
	_ = coord.Close()
	require.NoError(t, installmarker.WriteNamed(snapFS, "wipe.started"))

	walFS := sim.NewSimFS(sim.NewRand(4))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord = wal.NewNodeWALCoordinator(w, clk)
	_, err = NewIdemStore(IdemStoreConfig{
		ShardID:        idemTestShard,
		Clock:          clk,
		WALCoord:       coord,
		SnapFS:         quarantineNoRenameFS{SimFS: snapFS},
		CommitTracking: true,
		StartFenced:    true,

		DefaultTTL: 24 * time.Hour,
	})
	require.Error(t, err)
	_ = coord.Close()
	snapFS.Crash(sim.PowerLossDropAll)
	walFS.Crash(sim.PowerLossDropAll)
	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, "install.inprogress")
	require.Contains(t, names, idemSnapFilename)

	f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	requireQuarantined(t, f2, snapFS)
	level, _ := logs.last(t)
	require.Equal(t, slog.LevelError, level)
}

// quarantineSizeFS reports the sizes in sizes instead of the real size.
type quarantineSizeFS struct {
	*sim.SimFS
	sizes map[string]int64
}

func (f quarantineSizeFS) Open(name string) (sys.File, error) {
	file, err := f.SimFS.Open(name)
	if sz, ok := f.sizes[name]; ok && err == nil {
		return quarantineSizeFile{
			File: file,
			size: sz,
		}, nil
	}
	return file, err
}

type quarantineSizeFile struct {
	sys.File
	size int64
}

func (f quarantineSizeFile) Size() (int64, error) { return f.size, nil }

// a file above the byte cap is deleted and not moved.  a move that takes the
// directory above the cap deletes the oldest entries first.
func TestQuarantineOversizeDeletesAndEvictsOldest(t *testing.T) {
	logs := captureQuarantineLog(t)
	now := time.Unix(1_700_000_000, 0)
	simFS := sim.NewSimFS(sim.NewRand(5))
	for _, name := range []string{"big", "quarantine/a-1-100", "quarantine/b-1-200", "small"} {
		f, err := simFS.Open(name)
		require.NoError(t, err)
		_, err = f.Pwrite([]byte("x"), 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	fs := quarantineSizeFS{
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
func TestQuarantineEvictionKeepsOlderEntryThatFits(t *testing.T) {
	captureQuarantineLog(t)
	now := time.Unix(1_700_000_000, 0)
	simFS := sim.NewSimFS(sim.NewRand(6))
	for _, name := range []string{"new", "quarantine/mid-1-200", "quarantine/old-1-100"} {
		f, err := simFS.Open(name)
		require.NoError(t, err)
		_, err = f.Pwrite([]byte("x"), 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}
	fs := quarantineSizeFS{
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
func TestQuarantinedReplicaIsNotElected(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := quarantineFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	_ = f.Close()
	_ = coord.Close()
	f, coord = openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(4)), snapFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()

	memCoord := NewMemCoordinator(clk)
	defer func() { _ = memCoord.Close() }()
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     idemTestShard,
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
		ShardID:  idemTestShard,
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
					idemTestShard: sr,
				},
			},
			ReceivedMono: clk.MonoNow(),
		},
	}
	ctrl := NewController(memCoord, ControllerConfig{Clock: clk})
	_, found := ctrl.SelectElectCandidate(tbl, shard, reports, clk.MonoNow())
	require.False(t, found, "a replica that quarantined its data must not be elected")

	sr.NeedsCatchup = false
	reports["n1"].Report.Shards[idemTestShard] = sr
	cand, found := ctrl.SelectElectCandidate(tbl, shard, reports, clk.MonoNow())
	require.True(t, found)
	require.Equal(t, "n1", cand.NodeID)
}
