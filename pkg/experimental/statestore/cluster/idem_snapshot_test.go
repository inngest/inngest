package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

const idemTestShard uint32 = 10

type idemRecordHook func(ctx context.Context, rec wal.Record) error

func (f idemRecordHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

// idemSnapSyncHookFS calls onTmpSync once, the next time idem.snap.tmp is
// synced.
type idemSnapSyncHookFS struct {
	sys.FileStore
	onTmpSync func()
}

func (f *idemSnapSyncHookFS) Open(name string) (sys.File, error) {
	file, err := f.FileStore.Open(name)
	if err != nil || name != idemSnapTmpFilename {
		return file, err
	}
	return &idemSnapSyncHookFile{
		File: file,
		fs:   f,
	}, nil
}

type idemSnapSyncHookFile struct {
	sys.File
	fs *idemSnapSyncHookFS
}

func (f *idemSnapSyncHookFile) Fdatasync() error {
	if fn := f.fs.onTmpSync; fn != nil {
		f.fs.onTmpSync = nil
		fn()
	}
	return f.File.Fdatasync()
}

type idemTestClaim struct {
	key string
	run ulid.ULID
}

// idemPrimaryRecords runs claims and then tombstones on a primary at term 1
// and returns the records it sends to followers.  LSN 1 is the term barrier.
func idemPrimaryRecords(t *testing.T, clk *sim.SimClock, claims []idemTestClaim, tombs map[string]time.Duration) []wal.Record {
	t.Helper()
	ctx := context.Background()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(1)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()
	p, err := NewIdemStore(IdemStoreConfig{
		ShardID:  idemTestShard,
		Clock:    clk,
		WALCoord: coord,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = p.Close() }()
	var recs []wal.Record
	p.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		recs = append(recs, rec)
		return nil
	}))
	_, err = p.AppendTermBarrier(1)
	require.NoError(t, err)
	for _, c := range claims {
		_, st, err := p.Claim(ctx, "acct", c.key, c.run, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	for _, c := range claims {
		ttl, ok := tombs[c.key]
		if !ok {
			continue
		}
		require.NoError(t, p.TombstoneWithRunID(ctx, "acct", c.key, c.run, clk.NowMS()+ttl.Milliseconds()))
	}
	return recs
}

// openIdemFollower opens a follower idempotency store as node.go does.
func openIdemFollower(t *testing.T, clk *sim.SimClock, walFS *sim.SimFS, snapFS sys.FileStore) (*IdemStore, *wal.NodeWALCoordinator) {
	t.Helper()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:        idemTestShard,
		Clock:          clk,
		WALCoord:       coord,
		SnapFS:         snapFS,
		CommitTracking: true,
		StartFenced:    true,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	return s, coord
}

func idemTestRun(i int) ulid.ULID {
	return ulid.MustNew(uint64(1_700_000_000_000+i), nil)
}

// a restarted follower replays tombstones that are not committed over
// committed claims.  one of the tombstones has expired at the restart.
// idem.snap at the committed LSN and a truncate to that LSN must keep both
// claims.
func TestIdemReplayKeepsCommittedEntryUnderUncommittedTail(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	claims := []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
		{key: "J", run: idemTestRun(2)},
		{key: "X", run: idemTestRun(3)},
	}
	recs := idemPrimaryRecords(t, clk, claims, map[string]time.Duration{
		"K": 24 * time.Hour,
		"J": time.Hour,
	})
	require.Len(t, recs, 5)
	require.Equal(t, uint64(2), recs[0].LSN)
	require.Equal(t, uint64(6), recs[4].LSN)

	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	// K (LSN 2) and J (LSN 3) commit, and idem.snap is written at LSN 3.
	require.NoError(t, f.ApplyReplicatedWithCommit(recs[:2], 3))
	require.NoError(t, f.ReclaimWAL())
	// X (LSN 4) commits.  the tombstones at LSN 5 and 6 are durable only.
	require.NoError(t, f.ApplyReplicatedWithCommit(recs[2:], 4))
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	_ = f.Close()
	_ = coord.Close()

	clk.Advance(2 * time.Hour)
	f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	require.Equal(t, uint64(4), f2.AppliedLSN())
	require.Equal(t, uint64(4), f2.CommittedLSN())
	require.Equal(t, uint64(6), f2.DurableLSN())

	// the follower serves again and the reclaim loop writes idem.snap at 4.
	f2.Unfence(1)
	require.NoError(t, f2.ReclaimWAL())

	// the new primary does not have LSN 5 and 6.
	_, _, _, err = f2.Fence()
	require.NoError(t, err)
	require.NoError(t, f2.TruncateWAL(1, 4, recs[2].PrefixHash))
	require.NoError(t, f2.RebuildFromWAL(4))
	f2.Unfence(1)
	for _, c := range claims {
		id, st, err := f2.LookupContext(ctx, "acct", c.key)
		require.NoError(t, err)
		require.Equal(t, IdemClaimExists, st, "committed claim %s", c.key)
		require.Equal(t, c.run, id, "committed claim %s", c.key)
	}
}

// a fenced follower in catchup writes idem.snap for its committed records, so
// its WAL floor moves.  the checkpoint must stop at the commit point, because
// a truncate can remove the records above it.
func TestIdemReclaimWALFencedStoreCheckpointsCommitted(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
		{key: "J", run: idemTestRun(2)},
	}, nil)
	require.Len(t, recs, 2)
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	committed := recs[0].LSN
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, committed))
	_, durable, _, _ := f.WALState()
	require.Greater(t, durable, committed, "the follower must contain a record above the commit point")

	require.True(t, f.IsFenced())
	require.NoError(t, f.ReclaimWAL())
	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, idemSnapFilename)
	require.Equal(t, committed, f.rt.CheckpointLSN())
	safe, ok := coord.EffectiveSafeLSN(idemTestShard)
	require.True(t, ok)
	require.Equal(t, committed+1, safe, "the WAL floor must keep the record above the commit point")
}

// a RecShardReset is written while ReclaimWAL syncs idem.snap.tmp.  the
// reclaim pass must not install idem.snap past the reset WAL tip.
func TestIdemReclaimWALDropsPassThatOverlapsReset(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
		{key: "J", run: idemTestRun(2)},
	}, nil)
	hookFS := &idemSnapSyncHookFS{
		FileStore: sim.NewSimFS(sim.NewRand(3)),
	}
	f, coord := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), hookFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], 2))
	require.NoError(t, f.ReclaimWAL())
	require.NoError(t, f.ApplyReplicatedWithCommit(recs[1:], 3))

	var resetErr error
	hookFS.onTmpSync = func() {
		resetErr = coord.WAL().AppendShardReset(idemTestShard, 1, 2, recs[0].PrefixHash)
	}
	require.NoError(t, f.ReclaimWAL())
	require.NoError(t, resetErr)

	// Reclaim dropped the stale snapshot pass (LSN 3), leaving idem.snap at LSN 2.
	_, snapLSN, _, _, err := f.readDiskSnapshotFileLocked(idemSnapFilename)
	require.NoError(t, err)
	require.Equal(t, uint64(2), snapLSN, "ReclaimWAL must not install idem.snap past the concurrent reset WAL tip")

	// Rolling back below already-committed/applied LSN 3 requires catchup under committed-only runtime.
	require.ErrorIs(t, f.RebuildFromWAL(2), ErrNeedCatchup)
}

// a follower batch arrives while ReclaimWAL syncs idem.snap.tmp.  the batch
// must apply without a wait for the snapshot write.
func TestIdemReclaimWALWritesSnapshotWithoutApplyMu(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
		{key: "J", run: idemTestRun(2)},
	}, nil)
	hookFS := &idemSnapSyncHookFS{
		FileStore: sim.NewSimFS(sim.NewRand(3)),
	}
	f, coord := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), hookFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], 2))

	var applyErr error
	hookFS.onTmpSync = func() {
		// If ReclaimWAL held the runtime apply lock across idem.snap.tmp sync,
		// ApplyReplicatedWithCommit would deadlock here.
		applyErr = f.ApplyReplicatedWithCommit(recs[1:], 3)
	}
	require.NoError(t, f.ReclaimWAL())
	require.NoError(t, applyErr)
	require.Equal(t, uint64(3), f.CommittedLSN())

	names, err := hookFS.List()
	require.NoError(t, err)
	require.Contains(t, names, idemSnapFilename)
	for _, c := range []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
		{key: "J", run: idemTestRun(2)},
	} {
		id, st, err := f.LookupContext(ctx, "acct", c.key)
		require.NoError(t, err)
		require.Equal(t, IdemClaimExists, st, c.key)
		require.Equal(t, c.run, id, c.key)
	}
}

// a fenced store can miss committed keys and can contain keys that are not
// committed.  every lookup on it returns ErrFenced, as the run engine does.
func TestIdemLookupOnFencedStoreReturnsErrFenced(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
	}, nil)
	f, coord := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), sim.NewSimFS(sim.NewRand(3)))
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))

	_, _, err = f.LookupContext(ctx, "acct", "K")
	require.ErrorIs(t, err, engine.ErrFenced)
	_, _, err = f.LookupContext(ctx, "acct", "missing")
	require.ErrorIs(t, err, engine.ErrFenced)

	f.Unfence(1)
	id, st, err := f.LookupContext(ctx, "acct", "K")
	require.NoError(t, err)
	require.Equal(t, IdemClaimExists, st)
	require.Equal(t, idemTestRun(1), id)
	_, st, err = f.LookupContext(ctx, "acct", "missing")
	require.NoError(t, err)
	require.Equal(t, IdemClaimNotFound, st)
}

// two replicas with the same keys must write the same snapshot bytes.
func TestIdemSnapshotBytesAreSorted(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(2)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:  idemTestShard,
		Clock:    clk,
		WALCoord: coord,
		SnapFS:   snapFS,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	for i := 39; i >= 0; i-- {
		_, _, err := s.Claim(ctx, "acct", fmt.Sprintf("k%02d", i), idemTestRun(i), time.Hour)
		require.NoError(t, err)
	}

	blob, err := s.Snapshot()
	require.NoError(t, err)
	r := newBinReader(blob)
	_, err = r.getUint32()
	require.NoError(t, err)
	_, err = r.getUint8()
	require.NoError(t, err)
	count, err := r.getUint32()
	require.NoError(t, err)
	require.Equal(t, uint32(40), count)
	var wireKeys []string
	for range count {
		_, err := r.getString()
		require.NoError(t, err)
		key, err := r.getString()
		require.NoError(t, err)
		r.off += 16
		_, err = r.getInt64()
		require.NoError(t, err)
		_, err = r.getBool()
		require.NoError(t, err)
		wireKeys = append(wireKeys, key)
	}
	require.True(t, slices.IsSorted(wireKeys), "Snapshot key order %v", wireKeys)

	require.NoError(t, s.ReclaimWAL())
	_, _, _, items, err := s.readDiskSnapshotFileLocked(idemSnapFilename)
	require.NoError(t, err)
	diskKeys := make([]string, 0, len(items))
	for _, it := range items {
		diskKeys = append(diskKeys, it.mk.key)
	}
	require.Len(t, diskKeys, 40)
	require.True(t, slices.IsSorted(diskKeys), "idem.snap key order %v", diskKeys)
}

// a rebuild finds idem.snap past the WAL tip and refuses.  before it returns,
// the shard is reset to empty on disk, so a restart does not load the keys
// that the WAL no longer has.
func TestIdemRebuildRefusalResetsShardOnDisk(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
		{key: "J", run: idemTestRun(2)},
	}, nil)
	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 3))
	require.NoError(t, f.ReclaimWAL())

	// the WAL tip for the shard goes back to LSN 2, below idem.snap at 3.
	require.NoError(t, coord.WAL().AppendShardReset(idemTestShard, 1, 2, recs[0].PrefixHash))
	require.ErrorIs(t, f.RebuildFromWAL(2), ErrNeedCatchup)
	_ = f.Close()
	_ = coord.Close()

	f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	require.LessOrEqual(t, f2.AppliedLSN(), f2.DurableLSN())
	require.True(t, f2.NeedsCatchup())
	f2.Unfence(1)
	require.True(t, f2.IsFenced())
	_, _, err = f2.LookupContext(ctx, "acct", "J")
	require.ErrorIs(t, err, engine.ErrFenced)
	require.Empty(t, f2.stripes[idemStripeIndex("acct", "J")].entries)
}

// the node stops after the RecShardReset of an unmount and before idem.snap
// is removed.  the next start must not load idem.snap over the reset WAL.
func TestIdemStartupIgnoresSnapshotPastWALReset(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
	}, nil)
	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
	require.NoError(t, f.ReclaimWAL())
	_ = f.Close()
	require.NoError(t, coord.WAL().AppendShardReset(idemTestShard, 0, 0, 0))
	_ = coord.Close()
	walFS.Crash(sim.PowerLossDropAll)
	snapFS.Crash(sim.PowerLossDropAll)

	f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	require.Equal(t, uint64(0), f2.AppliedLSN())
	require.True(t, f2.NeedsCatchup())
	f2.Unfence(0)
	require.True(t, f2.IsFenced())
	_, _, err = f2.LookupContext(ctx, "acct", "K")
	require.ErrorIs(t, err, engine.ErrFenced)
	require.Empty(t, f2.stripes[idemStripeIndex("acct", "K")].entries)

	// the reset is durable, so a second start finds the same empty shard.
	_ = f2.Close()
	_ = coord2.Close()
	f3, coord3 := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f3.Close()
		_ = coord3.Close()
	}()
	require.Equal(t, uint64(0), f3.AppliedLSN())
}

// unmountShard must not remove idem.snap when the RecShardReset fails.
// without the reset, the WAL tail without idem.snap is a shard that lost keys.
func TestIdemUnmountKeepsSnapshotWhenResetFails(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
	}, nil)
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
	require.NoError(t, f.ReclaimWAL())

	memCoord := NewMemCoordinator(clk)
	defer func() { _ = memCoord.Close() }()
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     idemTestShard,
		Kind:        ShardKindIdem,
		NodeID:      "n1",
		BootID:      "n1-boot-1",
		SelfAddr:    "n1:9000",
		Clock:       clk,
		WALCoord:    coord,
		Coordinator: memCoord,
		IdemStore:   f,
	})
	require.NoError(t, err)
	ms := &mountedShard{
		shardID: idemTestShard,
		kind:    ShardKindIdem,
		idem:    f,
		replica: rep,
	}
	n := &Node{
		walCoord: coord,
		replicas: map[uint32]*mountedShard{
			idemTestShard: ms,
		},
	}

	// the shared WAL is closed, so AppendShardReset fails after WipeForInstall
	// wrote install.inprogress; a subsequent reopen fails closed into
	// NeedsCatchup rather than silently serving empty/partial state.
	require.NoError(t, coord.Close())
	n.unmountShard(ms, true)

	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, "install.inprogress")
}

type failRenameSnapFS struct {
	sys.FileStore
	err error
}

func (f *failRenameSnapFS) Rename(oldName, newName string) error {
	if oldName == idemSnapTmpFilename && newName == idemSnapFilename {
		return f.err
	}
	return f.FileStore.Rename(oldName, newName)
}

type failSnapReadSnapFS struct {
	sys.FileStore
	err error
}

func (f *failSnapReadSnapFS) Open(name string) (sys.File, error) {
	file, err := f.FileStore.Open(name)
	if err != nil || name != idemSnapFilename {
		return file, err
	}
	return &failReadFile{File: file, err: f.err}, nil
}

type failReadFile struct {
	sys.File
	err error
}

func (f *failReadFile) Pread(_ []byte, _ int64) (int, error) {
	return 0, f.err
}

func TestIdemStoreRestoreCrashAndTransientReadNeverSilentlyWipesKeys(t *testing.T) {
	ctx := context.Background()

	t.Run("power_loss_after_wal_reset_before_commit_recovers_from_tmp", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		p, _ := newIdemPrimary(t, clk)
		run1, run2 := idemTestRun(1), idemTestRun(2)
		_, st, err := p.Claim(ctx, "acct", "k1", run1, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		_, st, err = p.Claim(ctx, "acct", "k2", run2, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		require.NoError(t, p.TombstoneWithRunID(ctx, "acct", "k2", run2, clk.NowMS()+(24*time.Hour).Milliseconds()))

		blob, err := p.Snapshot()
		require.NoError(t, err)
		pTerm, pLSN, _, pHash := p.WALState()
		require.Greater(t, pLSN, uint64(0))

		walFS := sim.NewSimFS(sim.NewRand(701))
		snapFS := sim.NewSimFS(sim.NewRand(702))
		crashFS := &failRenameSnapFS{FileStore: snapFS, err: errors.New("crash before commit rename")}

		f, coord := openIdemFollower(t, clk, walFS, crashFS)
		err = f.Restore(blob, pTerm, pLSN, pHash)
		require.Error(t, err)
		require.True(t, f.NeedsCatchup())
		f.Unfence(pTerm)
		require.True(t, f.IsFenced())
		_ = f.Close()
		_ = coord.Close()

		// Simulate sudden power loss dropping all unsynced file data and dir entries.
		walFS.Crash(sim.PowerLossDropAll)
		snapFS.Crash(sim.PowerLossDropAll)

		names, err := snapFS.List()
		require.NoError(t, err)
		require.Contains(t, names, idemSnapTmpFilename, "idem.snap.tmp dir entry must survive power loss")
		require.Contains(t, names, "install.inprogress", "install marker must survive power loss")

		// Unified N13 install fails closed on reopen when install.inprogress
		// survived a crash before commit rename, keeping the shard fenced until
		// a clean snapshot install completes.
		f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
		defer func() {
			_ = f2.Close()
			_ = coord2.Close()
		}()
		require.True(t, f2.NeedsCatchup())
		f2.Unfence(pTerm)
		require.True(t, f2.IsFenced())

		// Clean Restore clears install.inprogress and NeedsCatchup and restores every key.
		require.NoError(t, f2.Restore(blob, pTerm, pLSN, pHash))
		require.False(t, f2.NeedsCatchup())
		require.Equal(t, pLSN, f2.AppliedLSN())
		require.Equal(t, pLSN, f2.CommittedLSN())

		names, err = snapFS.List()
		require.NoError(t, err)
		require.Contains(t, names, idemSnapFilename)
		require.NotContains(t, names, idemSnapTmpFilename)
		require.NotContains(t, names, "install.inprogress")

		f2.Unfence(pTerm)
		got1, st1, err := f2.LookupContext(ctx, "acct", "k1")
		require.NoError(t, err)
		require.Equal(t, IdemClaimExists, st1)
		require.Equal(t, run1, got1)
		got2, st2, err := f2.LookupContext(ctx, "acct", "k2")
		require.NoError(t, err)
		require.Equal(t, IdemClaimTombstone, st2)
		require.Equal(t, run2, got2)
	})

	t.Run("missing_snap_with_wal_reset_anchor_sets_needs_catchup", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		p, _ := newIdemPrimary(t, clk)
		_, _, err := p.Claim(ctx, "acct", "k1", idemTestRun(1), 24*time.Hour)
		require.NoError(t, err)
		blob, err := p.Snapshot()
		require.NoError(t, err)
		pTerm, pLSN, _, pHash := p.WALState()
		require.Greater(t, pLSN, uint64(0))

		walFS := sim.NewSimFS(sim.NewRand(703))
		snapFS := sim.NewSimFS(sim.NewRand(704))
		f, coord := openIdemFollower(t, clk, walFS, snapFS)
		require.NoError(t, f.Restore(blob, pTerm, pLSN, pHash))
		_ = f.Close()
		_ = coord.Close()

		// Remove idem.snap while WAL retains ShardResetAnchor at pLSN > 0.
		require.NoError(t, snapFS.Remove(idemSnapFilename))
		require.NoError(t, snapFS.SyncDir())

		f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
		defer func() {
			_ = f2.Close()
			_ = coord2.Close()
		}()
		require.True(t, f2.NeedsCatchup(), "missing snapshot under WAL reset anchor must require catchup")
		require.Equal(t, uint64(0), f2.AppliedLSN())
		require.Equal(t, uint64(0), f2.DurableLSN())
		names, err := snapFS.List()
		require.NoError(t, err)
		require.Contains(t, names, "install.inprogress")
	})

	t.Run("missing_snap_with_wal_checkpoint_gt_1_sets_needs_catchup", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		recs := idemPrimaryRecords(t, clk, []idemTestClaim{
			{key: "k1", run: idemTestRun(1)},
			{key: "k2", run: idemTestRun(2)},
		}, nil)

		walFS := sim.NewSimFS(sim.NewRand(705))
		snapFS := sim.NewSimFS(sim.NewRand(706))
		f, coord := openIdemFollower(t, clk, walFS, snapFS)
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)
		f.Unfence(1)
		require.NoError(t, f.ApplyReplicatedWithCommit(recs, recs[len(recs)-1].LSN))
		require.NoError(t, f.ReclaimWAL())
		_, err = coord.Reclaim(0)
		require.NoError(t, err)
		require.Greater(t, coord.WAL().Checkpoint(idemTestShard), uint64(1))
		_ = f.Close()
		_ = coord.Close()

		// Remove idem.snap while WAL checkpoint > 1 persists.
		require.NoError(t, snapFS.Remove(idemSnapFilename))
		require.NoError(t, snapFS.SyncDir())

		f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
		defer func() {
			_ = f2.Close()
			_ = coord2.Close()
		}()
		require.True(t, f2.NeedsCatchup(), "missing snapshot under WAL checkpoint > 1 must require catchup")
		require.Equal(t, uint64(0), f2.AppliedLSN())
		require.Equal(t, uint64(0), f2.DurableLSN())
		names, err := snapFS.List()
		require.NoError(t, err)
		require.Contains(t, names, "install.inprogress")
	})

	t.Run("transient_io_error_reading_tmp_preserves_file_for_reopen", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		p, _ := newIdemPrimary(t, clk)
		run1 := idemTestRun(10)
		_, st, err := p.Claim(ctx, "acct", "k-keep", run1, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)

		blob, err := p.Snapshot()
		require.NoError(t, err)
		pTerm, pLSN, _, pHash := p.WALState()

		walFS := sim.NewSimFS(sim.NewRand(707))
		snapFS := sim.NewSimFS(sim.NewRand(708))
		f, coord := openIdemFollower(t, clk, walFS, snapFS)
		require.NoError(t, f.Restore(blob, pTerm, pLSN, pHash))
		_ = f.Close()
		_ = coord.Close()

		// First reopen hits a transient EIO when reading idem.snap.
		ioErr := errors.New("transient EIO")
		wFail, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coordFail := wal.NewNodeWALCoordinator(wFail, clk)
		_, err = NewIdemStore(IdemStoreConfig{
			ShardID:        idemTestShard,
			Clock:          clk,
			WALCoord:       coordFail,
			SnapFS:         &failSnapReadSnapFS{FileStore: snapFS, err: ioErr},
			CommitTracking: true,
			StartFenced:    true,
			DefaultTTL:     24 * time.Hour,
		})
		require.ErrorIs(t, err, ioErr)
		_ = coordFail.Close()

		// idem.snap must still be intact on disk after the transient read error.
		names, err := snapFS.List()
		require.NoError(t, err)
		require.Contains(t, names, idemSnapFilename)

		// Second reopen with healthy FS recovers all keys cleanly.
		f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
		defer func() {
			_ = f2.Close()
			_ = coord2.Close()
		}()
		require.False(t, f2.NeedsCatchup())
		require.Equal(t, pLSN, f2.AppliedLSN())
		f2.Unfence(pTerm)
		got, st, err := f2.LookupContext(ctx, "acct", "k-keep")
		require.NoError(t, err)
		require.Equal(t, IdemClaimExists, st)
		require.Equal(t, run1, got)
	})
}

func TestIdemStoreSnapshotUpToConcurrentReclaimAndActualSnapLSN(t *testing.T) {
	ctx := context.Background()

	t.Run("pinned_floor_preserves_lsn50_under_overwrite_and_reclaim", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(801))
		snapFS := sim.NewSimFS(sim.NewRand(802))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		s, err := NewIdemStore(IdemStoreConfig{
			ShardID:        idemTestShard,
			Clock:          clk,
			WALCoord:       coord,
			SnapFS:         snapFS,
			CommitTracking: true,
			DefaultTTL:     24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = s.Close() }()

		// Auto-commit primary writes synchronously via hook so LSNs reach 100.
		s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
			s.SetCommittedLSN(rec.LSN)
			return nil
		}))

		_, err = s.AppendTermBarrier(1)
		require.NoError(t, err)
		s.SetCommittedLSN(1)

		run50 := idemTestRun(50)
		for lsn := 2; lsn <= 100; lsn++ {
			key := fmt.Sprintf("pad-%03d", lsn)
			rid := idemTestRun(lsn)
			if lsn == 50 {
				key = "target-key"
				rid = run50
			}
			_, st, err := s.Claim(ctx, "acct", key, rid, 24*time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, st)
		}
		require.Equal(t, uint64(100), s.CommittedLSN())

		// Pin snapshot floor at LSN 100 (simulating an in-flight SnapshotUpTo(100)).
		pinnedLSN, unpin := s.pinSnapFloor()
		require.Equal(t, uint64(100), pinnedLSN)
		require.Equal(t, uint64(101), s.minSnapFloor.Load())

		// Concurrent overwrite at LSN 101 + ReclaimWAL at 101 + second overwrite at LSN 102
		// with short expiry + clock advance + SweepExpired + ReclaimWAL at 102.
		now := clk.NowMS()
		require.NoError(t, s.TombstoneWithRunID(ctx, "acct", "target-key", run50, now+(10*time.Minute).Milliseconds()))
		require.Equal(t, uint64(101), s.CommittedLSN())
		require.NoError(t, s.ReclaimWAL())

		require.NoError(t, s.TombstoneWithRunID(ctx, "acct", "target-key", run50, now+(5*time.Minute).Milliseconds()))
		require.Equal(t, uint64(102), s.CommittedLSN())
		clk.Advance(6 * time.Minute)
		_ = s.SweepExpired()
		require.NoError(t, s.ReclaimWAL())

		// The committed claim from LSN 50 must still be preserved for the LSN 100 snapshot!
		mk := idemMapKey{accountID: "acct", key: "target-key"}
		st := &s.stripes[idemStripeIndex("acct", "target-key")]
		st.mu.RLock()
		ent, exists := st.entries[mk]
		eff, ok := effectiveCommittedIdemEntry(ent, pinnedLSN, true)
		st.mu.RUnlock()
		require.True(t, exists, "entry must not be deleted while snapshot floor is pinned below walLSN")
		require.True(t, ok, "LSN 50 version must still exist in prevs for LSN 100 snapshot")
		require.Equal(t, uint64(50), eff.walLSN)
		require.Equal(t, run50, eff.runID)
		require.False(t, eff.tombstoned)

		// Unpinning releases the floor and allows subsequent ReclaimWAL to sweep the expired entry.
		unpin()
		require.Equal(t, uint64(0), s.minSnapFloor.Load())
		require.NoError(t, s.ReclaimWAL())
		st.mu.RLock()
		_, stillExists := st.entries[mk]
		st.mu.RUnlock()
		require.False(t, stillExists, "expired entry should be swept once snapshot unpins")
	})

	t.Run("snapshot_up_to_with_lsn_returns_actual_lsn_and_concurrent_race", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(803))
		snapFS := sim.NewSimFS(sim.NewRand(804))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		s, err := NewIdemStore(IdemStoreConfig{
			ShardID:        idemTestShard,
			Clock:          clk,
			WALCoord:       coord,
			SnapFS:         snapFS,
			CommitTracking: true,
			DefaultTTL:     24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = s.Close() }()

		s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
			s.SetCommittedLSN(rec.LSN)
			return nil
		}))

		_, err = s.AppendTermBarrier(1)
		require.NoError(t, err)
		s.SetCommittedLSN(1)

		runK := idemTestRun(1)
		_, st, err := s.Claim(ctx, "acct", "k-stable", runK, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		_, st, err = s.Claim(ctx, "acct", "k-other", idemTestRun(2), 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)

		// SnapshotUpToWithLSN(0) must return actual committed LSN (3), not 0.
		blob0, actual0, err := s.SnapshotUpToWithLSN(0)
		require.NoError(t, err)
		require.Equal(t, uint64(3), actual0)
		require.NotEmpty(t, blob0)

		// SnapshotUpToWithLSN(2) returns actual committed LSN (3) >= 2.
		_, actual2, err := s.SnapshotUpToWithLSN(2)
		require.NoError(t, err)
		require.Equal(t, uint64(3), actual2)

		// Requesting above committed LSN aborts cleanly.
		_, _, err = s.SnapshotUpToWithLSN(4)
		require.ErrorIs(t, err, ErrCatchupAborted)

		// Concurrent writers + ReclaimWAL + SnapshotUpToWithLSN must never drop k-stable.
		var wg sync.WaitGroup
		stop := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				exp := clk.NowMS() + (time.Duration(24*60-i) * time.Minute).Milliseconds()
				_ = s.TombstoneWithRunID(ctx, "acct", "k-stable", runK, exp)
				_ = s.ReclaimWAL()
			}
			close(stop)
		}()
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, snapLSN, err := s.SnapshotUpToWithLSN(0)
				require.NoError(t, err)
				require.GreaterOrEqual(t, snapLSN, uint64(3))
				r := newBinReader(data)
				_, err = r.getUint32()
				require.NoError(t, err)
				_, err = r.getUint8()
				require.NoError(t, err)
				cnt, err := r.getUint32()
				require.NoError(t, err)
				foundStable := false
				for range cnt {
					_, err := r.getString()
					require.NoError(t, err)
					k, err := r.getString()
					require.NoError(t, err)
					r.off += 16 + 8 + 1
					if k == "k-stable" {
						foundStable = true
					}
				}
				require.True(t, foundStable, "k-stable must never disappear from SnapshotUpToWithLSN under concurrent overwrite+ReclaimWAL")
			}
		}()
		wg.Wait()
	})

	t.Run("catchup_start_updates_resp_snap_lsn_and_prefix_hash", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		mt := NewMemTransport(clk)
		walFS := sim.NewSimFS(sim.NewRand(805))
		snapFS := sim.NewSimFS(sim.NewRand(806))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		s, err := NewIdemStore(IdemStoreConfig{
			ShardID:        idemTestShard,
			Clock:          clk,
			WALCoord:       coord,
			SnapFS:         snapFS,
			CommitTracking: true,
			StartFenced:    true,
			DefaultTTL:     24 * time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = s.Close() }()

		primary, err := NewReplica(ReplicaConfig{
			ShardID:     idemTestShard,
			Kind:        ShardKindIdem,
			NodeID:      "node-1",
			BootID:      "boot-node-1",
			SelfAddr:    "node-1",
			Clock:       clk,
			WALCoord:    coord,
			Transport:   mt,
			IdemStore:   s,
			ResolveAddr: func(id string) string { return id },
		})
		require.NoError(t, err)
		defer primary.Stop()

		tbl := &Table{
			Version: 1,
			Nodes: map[string]NodeRow{
				"node-1": {ID: "node-1", Addr: "node-1", BootID: "boot-node-1"},
			},
			Shards: map[uint32]ShardRow{
				idemTestShard: {
					ShardID:          idemTestShard,
					Kind:             ShardKindIdem,
					Epoch:            1,
					Term:             1,
					Primary:          "node-1",
					PrimaryBootID:    "boot-node-1",
					MinCommittedTerm: 0,
					Replicas:         []string{"node-1"},
					InSync:           []string{"node-1"},
				},
			},
		}
		require.NoError(t, primary.ApplyTable(ctx, tbl))
		_, barrierLSN, _, barrierHash := s.WALState()
		require.Equal(t, uint64(1), barrierLSN)

		_, st, err := s.Claim(ctx, "acct", "k-catchup", idemTestRun(77), 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
		_, lsn2, _, hash2 := s.WALState()
		require.Equal(t, uint64(2), lsn2)
		require.NotEqual(t, barrierHash, hash2)

		// Force initial SubscribeWithState snapLSN to lag at barrierLSN (1) while
		// IdemStore already has committed state at lsn2 (2). HandleCatchupStart
		// must advance resp.SnapLSN and resp.PrefixHash to match actualSnapLSN.
		primary.Tail().ResetWithState(1, barrierLSN, barrierHash)
		resp := primary.HandleCatchupStart(ctx, CatchupStartReqMsg{
			ShardID:           idemTestShard,
			Epoch:             1,
			Term:              1,
			SessionID:         99,
			FollowerID:        "node-2",
			FollowerAddr:      "node-2",
			NeedsFullSnapshot: true,
		})
		require.True(t, resp.OK, "HandleCatchupStart failed: %s", resp.ErrMsg)
		defer primary.HandleCatchupDone(CatchupDoneReqMsg{
			ShardID:    idemTestShard,
			SessionID:  99,
			FollowerID: "node-2",
			Abort:      true,
		})
		require.Equal(t, lsn2, resp.SnapLSN, "resp.SnapLSN must match actualSnapLSN, not stale tail LSN")
		require.Equal(t, hash2, resp.PrefixHash, "resp.PrefixHash must match actualSnapLSN record hash")
		require.Equal(t, IdemMemSnapshotEngineTag, resp.EngineTag)
		require.NotEmpty(t, resp.ColdBlocks)
	})
}

func TestIdemStoreApplyReplicatedPreWALValidationAndFlushPendingNoSkip(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K1", run: idemTestRun(1)},
		{key: "K2", run: idemTestRun(2)},
		{key: "K3", run: idemTestRun(3)},
	}, nil)
	require.Len(t, recs, 3)

	walFS := sim.NewSimFS(sim.NewRand(901))
	snapFS := sim.NewSimFS(sim.NewRand(902))
	f, coord := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)

	// 1. Pre-WAL payload validation rejects malformed records BEFORE appending anything to WAL.
	durBefore := f.DurableLSN()
	_, _, stagedBefore, _ := f.WALState()

	// 1a: valid LSN 2 + truncated RecUpdateMeta at LSN 3 -> entire batch rejected pre-WAL.
	badTrunc := wal.Record{
		Type:       wal.RecUpdateMeta,
		ShardID:    idemTestShard,
		Term:       1,
		LSN:        3,
		PrefixHash: 0xdeadbeef,
		Payload:    []byte{1, 2, 3},
	}
	err = f.ApplyReplicatedWithCommit([]wal.Record{recs[0], badTrunc}, 3)
	require.ErrorIs(t, err, ErrInvalidMessage)
	require.Equal(t, durBefore, f.DurableLSN())
	_, _, stagedAfter, _ := f.WALState()
	require.Equal(t, stagedBefore, stagedAfter)
	require.Equal(t, 0, f.engAdapter.staging.Len())

	// 1b: unknown idem WAL op in RecUpdateMeta -> rejected pre-WAL.
	badOp := wal.Record{
		Type:       wal.RecUpdateMeta,
		ShardID:    idemTestShard,
		Term:       1,
		LSN:        2,
		PrefixHash: 0xdeadbeef,
		Payload:    encodeIdemWALPayload(99, "acct", "bad-op", idemTestRun(99), clk.NowMS()+time.Hour.Milliseconds()),
	}
	err = f.ApplyReplicatedWithCommit([]wal.Record{badOp}, 2)
	require.ErrorIs(t, err, ErrInvalidMessage)
	require.Equal(t, durBefore, f.DurableLSN())

	// 1c: malformed RecTermBarrier payload -> rejected pre-WAL.
	badBarrier := wal.Record{
		Type:       wal.RecTermBarrier,
		ShardID:    idemTestShard,
		Term:       2,
		LSN:        2,
		PrefixHash: 0xdeadbeef,
		Payload:    []byte{0x01},
	}
	err = f.ApplyReplicatedWithCommit([]wal.Record{badBarrier}, 2)
	require.ErrorIs(t, err, wal.ErrInvalidRecord)
	require.Equal(t, durBefore, f.DurableLSN())

	// 2. Non-contiguous batch (LSN 2 + LSN 4) is rejected pre-WAL without partial
	// appends; valid uncommitted LSN 2 stays staged in ListStaging until committed.
	err = f.ApplyReplicatedWithCommit([]wal.Record{recs[0], recs[2]}, 1)
	require.Error(t, err)
	require.Equal(t, uint64(1), f.DurableLSN())
	require.Equal(t, 0, f.engAdapter.staging.Len())

	require.NoError(t, f.ApplyReplicatedWithCommit([]wal.Record{recs[0]}, 1))
	require.Equal(t, uint64(2), f.DurableLSN())
	require.Equal(t, 1, f.engAdapter.staging.Len())

	// Uncommitted LSN 2 stays staged until committed.
	require.NoError(t, f.FlushPendingReplicated())
	require.Equal(t, uint64(1), f.AppliedLSN())
	require.Equal(t, 1, f.engAdapter.staging.Len())

	// Advancing commit to LSN 2 and flushing applies LSN 2.
	f.SetCommittedLSN(2)
	require.NoError(t, f.FlushPendingReplicated())
	require.Equal(t, uint64(2), f.AppliedLSN())
	got1, st1, err := f.LookupContext(ctx, "acct", "K1")
	require.NoError(t, err)
	require.Equal(t, IdemClaimExists, st1)
	require.Equal(t, idemTestRun(1), got1)

	// 3. Replicating LSN 3 uncommitted then advancing commit and flushing applies LSN 3.
	require.NoError(t, f.ApplyReplicatedWithCommit([]wal.Record{recs[1]}, 2))
	require.Equal(t, uint64(3), f.DurableLSN())
	require.Equal(t, uint64(2), f.AppliedLSN())
	require.Equal(t, 1, f.engAdapter.staging.Len())

	f.SetCommittedLSN(3)
	require.NoError(t, f.FlushPendingReplicated())
	require.Equal(t, uint64(3), f.AppliedLSN())
	got2, st2, err := f.LookupContext(ctx, "acct", "K2")
	require.NoError(t, err)
	require.Equal(t, IdemClaimExists, st2)
	require.Equal(t, idemTestRun(2), got2)

	// 4. FlushPendingReplicated refuses to blindly advance appliedLSN across missing WAL records.
	require.NoError(t, coord.WAL().AppendShardReset(idemTestShard, 1, 10, 0xbeef))
	require.Equal(t, uint64(10), f.DurableLSN())
	f.SetCommittedLSN(10)
	_ = f.FlushPendingReplicated()
	require.Equal(t, uint64(3), f.AppliedLSN(), "appliedLSN must not advance past unapplied/missing WAL gap")
}

func TestIdemStoreCloseDrainsInFlightStageWAL(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	f, coord := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(950)), sim.NewSimFS(sim.NewRand(951)))
	defer func() { _ = coord.Close() }()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.EnableCommitTracking(false)
	f.Unfence(1)

	// Pause an in-flight Claim inside Runtime.Stage right before the WAL append.
	inStage := make(chan struct{})
	releaseStage := make(chan struct{})
	sim.SetPointHook(func(point string) {
		if point == "shard.stage.before_wal" {
			select {
			case <-inStage:
			default:
				close(inStage)
			}
			<-releaseStage
		}
	})
	defer sim.SetPointHook(nil)

	claimDone := make(chan error, 1)
	go func() {
		_, _, cErr := f.Claim(context.Background(), "acct", "close-drain", idemTestRun(1), time.Hour)
		claimDone <- cErr
	}()

	select {
	case <-inStage:
	case <-time.After(2 * time.Second):
		close(releaseStage)
		t.Fatal("Claim did not reach shard.stage.before_wal")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- f.Close()
	}()

	// Close must set fenced=true promptly, yet wait for in-flight stage to drain.
	require.Eventually(t, func() bool {
		return f.IsFenced()
	}, time.Second, time.Millisecond)
	select {
	case err := <-closeDone:
		close(releaseStage)
		t.Fatalf("Close returned (%v) while in-flight Stage was still active", err)
	case <-time.After(20 * time.Millisecond):
	}
	require.False(t, f.rt.Closed())

	close(releaseStage)
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after in-flight Stage released")
	}
	<-claimDone
	require.True(t, f.rt.Closed())

	_, _, err = f.Claim(context.Background(), "acct", "after-close", idemTestRun(2), time.Hour)
	require.ErrorIs(t, err, engine.ErrEngineClosed)
}

// TestIdemFlushForSnapshotFlushesBufferedWAL verifies both memory and Pebble
// Idem FileSnapshotStores sync buffered local WAL records that already
// quorum-committed under WALDelay > 0 instead of failing catchup start.
func TestIdemFlushForSnapshotFlushesBufferedWAL(t *testing.T) {
	for _, pebbleMode := range []bool{false, true} {
		name := "mem"
		if pebbleMode {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC))
			walFS := sim.NewSimFS(sim.NewRand(7745))
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour), wal.WithLZ4(false))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)
			t.Cleanup(func() { _ = coord.Close() })

			cfg := IdemStoreConfig{
				ShardID:        idemTestShard,
				Clock:          clk,
				WAL:            w,
				WALCoord:       coord,
				CommitTracking: true,
				DefaultTTL:     24 * time.Hour,
			}
			if pebbleMode {
				cfg.PebbleDir = "/idem-buffered"
				cfg.PebbleFS = vfs.NewMem()
			} else {
				cfg.SnapFS = sim.NewSimFS(sim.NewRand(7746))
			}
			s, err := NewIdemStore(cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = s.Close() })

			// Simulate RF>=2 peer quorum ack committing the staged record before local Fdatasync.
			s.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				s.SetCommittedLSN(rec.LSN)
				return nil
			}))

			_, status, err := s.Claim(ctx, "acct", "buffered-idem", idemTestRun(1), time.Hour)
			require.NoError(t, err)
			require.Equal(t, IdemClaimCreated, status)

			snapLSN := s.CommittedLSN()
			require.Positive(t, snapLSN)
			require.Less(t, s.DurableLSN(), snapLSN, "precondition: committed record must still be buffered in local WAL")

			fss := s.FileSnapshotStore()
			require.NoError(t, fss.FlushForSnapshot(ctx, snapLSN, 0))
			require.GreaterOrEqual(t, s.DurableLSN(), snapLSN)

			// Genuinely unstaged future LSN must still be rejected.
			s.SetCommittedLSN(snapLSN + 1)
			require.ErrorIs(t, fss.FlushForSnapshot(ctx, snapLSN+1, 0), ErrCatchupAborted)
		})
	}
}
