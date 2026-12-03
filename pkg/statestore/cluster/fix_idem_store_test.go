package cluster

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

const fixIdemShard uint32 = 10

type fixIdemHook func(ctx context.Context, rec wal.Record) error

func (f fixIdemHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

// fixIdemSyncHookFS calls onTmpSync once, the next time idem.snap.tmp is
// synced.
type fixIdemSyncHookFS struct {
	sys.FileStore
	onTmpSync func()
}

func (f *fixIdemSyncHookFS) Open(name string) (sys.File, error) {
	file, err := f.FileStore.Open(name)
	if err != nil || name != idemSnapTmpFilename {
		return file, err
	}
	return &fixIdemSyncHookFile{
		File: file,
		fs:   f,
	}, nil
}

type fixIdemSyncHookFile struct {
	sys.File
	fs *fixIdemSyncHookFS
}

func (f *fixIdemSyncHookFile) Fdatasync() error {
	if fn := f.fs.onTmpSync; fn != nil {
		f.fs.onTmpSync = nil
		fn()
	}
	return f.File.Fdatasync()
}

type fixIdemClaim struct {
	key string
	run ulid.ULID
}

// fixIdemPrimaryRecs runs claims and then tombstones on a primary at term 1
// and returns the records it sends to followers.  LSN 1 is the term barrier.
func fixIdemPrimaryRecs(t *testing.T, clk *sim.SimClock, claims []fixIdemClaim, tombs map[string]time.Duration) []wal.Record {
	t.Helper()
	ctx := context.Background()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(1)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()
	p, err := NewIdemStore(IdemStoreConfig{
		ShardID:  fixIdemShard,
		Clock:    clk,
		WALCoord: coord,
	})
	require.NoError(t, err)
	defer func() { _ = p.Close() }()
	var recs []wal.Record
	p.SetReplicationHook(fixIdemHook(func(_ context.Context, rec wal.Record) error {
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
		require.NoError(t, p.Tombstone(ctx, "acct", c.key, clk.NowMS()+ttl.Milliseconds()))
	}
	return recs
}

// openFixIdemFollower opens a follower idempotency store as node.go does.
func openFixIdemFollower(t *testing.T, clk *sim.SimClock, walFS *sim.SimFS, snapFS sys.FileStore) (*IdemStore, *wal.NodeWALCoordinator) {
	t.Helper()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:        fixIdemShard,
		Clock:          clk,
		WALCoord:       coord,
		SnapFS:         snapFS,
		CommitTracking: true,
		StartFenced:    true,
	})
	require.NoError(t, err)
	return s, coord
}

func fixIdemRun(i int) ulid.ULID {
	return ulid.MustNew(uint64(1_700_000_000_000+i), nil)
}

// a restarted follower replays tombstones that are not committed over
// committed claims.  one of the tombstones has expired at the restart.
// idem.snap at the committed LSN and a truncate to that LSN must keep both
// claims.
func TestFixIdemReplayKeepsCommittedEntryUnderUncommittedTail(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	claims := []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
		{key: "J", run: fixIdemRun(2)},
		{key: "X", run: fixIdemRun(3)},
	}
	recs := fixIdemPrimaryRecs(t, clk, claims, map[string]time.Duration{
		"K": 24 * time.Hour,
		"J": time.Hour,
	})
	require.Len(t, recs, 5)
	require.Equal(t, uint64(2), recs[0].LSN)
	require.Equal(t, uint64(6), recs[4].LSN)

	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openFixIdemFollower(t, clk, walFS, snapFS)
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
	f2, coord2 := openFixIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	require.Equal(t, uint64(6), f2.AppliedLSN())
	require.Equal(t, uint64(4), f2.CommittedLSN())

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

// a fenced store can be between TruncateWAL and RebuildFromWAL.  ReclaimWAL
// must not write idem.snap from its memory.
func TestFixIdemReclaimWALSkipsFencedStore(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := fixIdemPrimaryRecs(t, clk, []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
	}, nil)
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openFixIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))

	require.True(t, f.IsFenced())
	require.NoError(t, f.ReclaimWAL())
	names, err := snapFS.List()
	require.NoError(t, err)
	require.NotContains(t, names, idemSnapFilename)

	f.Unfence(1)
	require.NoError(t, f.ReclaimWAL())
	names, err = snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, idemSnapFilename)
}

// a RecShardReset is written while ReclaimWAL syncs idem.snap.tmp.  the
// reclaim pass must not install idem.snap past the reset WAL tip.
func TestFixIdemReclaimWALDropsPassThatOverlapsReset(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := fixIdemPrimaryRecs(t, clk, []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
		{key: "J", run: fixIdemRun(2)},
	}, nil)
	hookFS := &fixIdemSyncHookFS{
		FileStore: sim.NewSimFS(sim.NewRand(3)),
	}
	f, coord := openFixIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), hookFS)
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

	applyMuHeld := false
	var resetErr error
	hookFS.onTmpSync = func() {
		if !f.applyMu.TryLock() {
			applyMuHeld = true
			return
		}
		f.applyMu.Unlock()
		resetErr = coord.WAL().AppendShardReset(fixIdemShard, 1, 2, recs[0].PrefixHash)
	}
	require.NoError(t, f.ReclaimWAL())
	require.False(t, applyMuHeld, "ReclaimWAL locks applyMu while it syncs idem.snap.tmp")
	require.NoError(t, resetErr)

	require.NoError(t, f.RebuildFromWAL(2))
	id, st, err := f.LookupContext(ctx, "acct", "K")
	require.NoError(t, err)
	require.Equal(t, IdemClaimExists, st)
	require.Equal(t, fixIdemRun(1), id)
	_, st, err = f.LookupContext(ctx, "acct", "J")
	require.NoError(t, err)
	require.Equal(t, IdemClaimNotFound, st)
}

// a follower batch arrives while ReclaimWAL syncs idem.snap.tmp.  the batch
// must apply without a wait for the snapshot write.
func TestFixIdemReclaimWALWritesSnapshotWithoutApplyMu(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := fixIdemPrimaryRecs(t, clk, []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
		{key: "J", run: fixIdemRun(2)},
	}, nil)
	hookFS := &fixIdemSyncHookFS{
		FileStore: sim.NewSimFS(sim.NewRand(3)),
	}
	f, coord := openFixIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), hookFS)
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], 2))

	applyMuHeld := false
	var applyErr error
	hookFS.onTmpSync = func() {
		if !f.applyMu.TryLock() {
			applyMuHeld = true
			return
		}
		f.applyMu.Unlock()
		applyErr = f.ApplyReplicatedWithCommit(recs[1:], 3)
	}
	require.NoError(t, f.ReclaimWAL())
	require.False(t, applyMuHeld, "ReclaimWAL locks applyMu while it syncs idem.snap.tmp")
	require.NoError(t, applyErr)
	require.Equal(t, uint64(3), f.CommittedLSN())

	names, err := hookFS.List()
	require.NoError(t, err)
	require.Contains(t, names, idemSnapFilename)
	for _, c := range []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
		{key: "J", run: fixIdemRun(2)},
	} {
		id, st, err := f.LookupContext(ctx, "acct", c.key)
		require.NoError(t, err)
		require.Equal(t, IdemClaimExists, st, c.key)
		require.Equal(t, c.run, id, c.key)
	}
}

// a fenced store can miss committed keys and can contain keys that are not
// committed.  every lookup on it returns ErrFenced, as the run engine does.
func TestFixIdemLookupOnFencedStoreReturnsErrFenced(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := fixIdemPrimaryRecs(t, clk, []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
	}, nil)
	f, coord := openFixIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), sim.NewSimFS(sim.NewRand(3)))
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
	require.Equal(t, fixIdemRun(1), id)
	_, st, err = f.LookupContext(ctx, "acct", "missing")
	require.NoError(t, err)
	require.Equal(t, IdemClaimNotFound, st)
}

// two replicas with the same keys must write the same snapshot bytes.
func TestFixIdemSnapshotBytesAreSorted(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(2)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:  fixIdemShard,
		Clock:    clk,
		WALCoord: coord,
		SnapFS:   snapFS,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	for i := 39; i >= 0; i-- {
		_, _, err := s.Claim(ctx, "acct", fmt.Sprintf("k%02d", i), fixIdemRun(i), time.Hour)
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
func TestFixIdemRebuildRefusalResetsShardOnDisk(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := fixIdemPrimaryRecs(t, clk, []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
		{key: "J", run: fixIdemRun(2)},
	}, nil)
	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openFixIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 3))
	require.NoError(t, f.ReclaimWAL())

	// the WAL tip for the shard goes back to LSN 2, below idem.snap at 3.
	require.NoError(t, coord.WAL().AppendShardReset(fixIdemShard, 1, 2, recs[0].PrefixHash))
	require.ErrorIs(t, f.RebuildFromWAL(2), ErrNeedCatchup)
	_ = f.Close()
	_ = coord.Close()

	f2, coord2 := openFixIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	require.LessOrEqual(t, f2.AppliedLSN(), f2.DurableLSN())
	f2.Unfence(1)
	_, st, err := f2.LookupContext(ctx, "acct", "J")
	require.NoError(t, err)
	require.Equal(t, IdemClaimNotFound, st)
}

// the node stops after the RecShardReset of an unmount and before idem.snap
// is removed.  the next start must not load idem.snap over the reset WAL.
func TestFixIdemStartupIgnoresSnapshotPastWALReset(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := fixIdemPrimaryRecs(t, clk, []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
	}, nil)
	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openFixIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
	require.NoError(t, f.ReclaimWAL())
	_ = f.Close()
	require.NoError(t, coord.WAL().AppendShardReset(fixIdemShard, 0, 0, 0))
	_ = coord.Close()
	walFS.Crash(sim.PowerLossDropAll)
	snapFS.Crash(sim.PowerLossDropAll)

	f2, coord2 := openFixIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	require.Equal(t, uint64(0), f2.AppliedLSN())
	f2.Unfence(0)
	_, st, err := f2.LookupContext(ctx, "acct", "K")
	require.NoError(t, err)
	require.Equal(t, IdemClaimNotFound, st)

	// the reset is durable, so a second start finds the same empty shard.
	_ = f2.Close()
	_ = coord2.Close()
	f3, coord3 := openFixIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f3.Close()
		_ = coord3.Close()
	}()
	require.Equal(t, uint64(0), f3.AppliedLSN())
}

// unmountShard must not remove idem.snap when the RecShardReset fails.
// without the reset, the WAL tail without idem.snap is a shard that lost keys.
func TestFixIdemUnmountKeepsSnapshotWhenResetFails(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := fixIdemPrimaryRecs(t, clk, []fixIdemClaim{
		{key: "K", run: fixIdemRun(1)},
	}, nil)
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openFixIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
	require.NoError(t, f.ReclaimWAL())

	memCoord := NewMemCoordinator(clk)
	defer func() { _ = memCoord.Close() }()
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     fixIdemShard,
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
		shardID: fixIdemShard,
		kind:    ShardKindIdem,
		idem:    f,
		replica: rep,
	}
	n := &Node{
		walCoord: coord,
		replicas: map[uint32]*mountedShard{
			fixIdemShard: ms,
		},
	}

	// the shared WAL is closed, so AppendShardReset fails.
	require.NoError(t, coord.Close())
	n.unmountShard(ms, true)

	names, err := snapFS.List()
	require.NoError(t, err)
	require.Contains(t, names, idemSnapFilename)
}
