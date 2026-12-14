package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// newIdemPrimary opens a primary at term 1 and returns it with the
// slice that collects the records it sends to followers.  LSN 1 is the term
// barrier.
func newIdemPrimary(t *testing.T, clk *sim.SimClock) (*IdemStore, *[]wal.Record) {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(1)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = coord.Close() })
	p, err := NewIdemStore(IdemStoreConfig{
		ShardID:  idemTestShard,
		Clock:    clk,
		WALCoord: coord,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	recs := &[]wal.Record{}
	p.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		*recs = append(*recs, rec)
		return nil
	}))
	_, err = p.AppendTermBarrier(1)
	require.NoError(t, err)
	return p, recs
}

// a restarted follower replays two tombstones for K that are not committed.
// idem.snap at the commit point must contain the committed claim K, and the
// committed tombstone J, not the claim under it.
func TestIdemReplayLinksNewestCommittedVersion(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	p, recsPtr := newIdemPrimary(t, clk)
	runK, runJ, runX := idemTestRun(1), idemTestRun(2), idemTestRun(3)
	for _, c := range []idemTestClaim{
		{key: "K", run: runK},
		{key: "J", run: runJ},
		{key: "X", run: runX},
	} {
		_, st, err := p.Claim(ctx, "acct", c.key, c.run, 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	now := clk.NowMS()
	require.NoError(t, p.TombstoneWithRunID(ctx, "acct", "J", runJ, now+(23*time.Hour).Milliseconds()))
	require.NoError(t, p.TombstoneWithRunID(ctx, "acct", "K", runK, now+(23*time.Hour).Milliseconds()))
	require.NoError(t, p.TombstoneWithRunID(ctx, "acct", "K", runK, now+(22*time.Hour).Milliseconds()))
	require.NoError(t, p.TombstoneWithRunID(ctx, "acct", "J", runJ, now+(22*time.Hour).Milliseconds()))
	recs := *recsPtr
	require.Len(t, recs, 7)
	require.Equal(t, uint64(2), recs[0].LSN)
	require.Equal(t, uint64(8), recs[6].LSN)

	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	// K (LSN 2) and J (LSN 3) commit, and idem.snap is written at LSN 3.
	require.NoError(t, f.ApplyReplicatedWithCommit(recs[:2], 3))
	require.NoError(t, f.ReclaimWAL())
	// X (LSN 4) and the first tombstone of J (LSN 5) commit.  the tombstones
	// at LSN 6, 7 and 8 are durable only.
	require.NoError(t, f.ApplyReplicatedWithCommit(recs[2:], 5))
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	_ = f.Close()
	_ = coord.Close()

	f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	require.Equal(t, uint64(8), f2.DurableLSN())
	require.Equal(t, uint64(5), f2.AppliedLSN())
	require.Equal(t, uint64(5), f2.CommittedLSN())
	f2.Unfence(1)
	require.NoError(t, f2.ReclaimWAL())

	_, snapLSN, _, items, err := f2.readDiskSnapshotFileLocked(idemSnapFilename)
	require.NoError(t, err)
	require.Equal(t, uint64(5), snapLSN)
	byKey := make(map[string]idemEntry, len(items))
	for _, it := range items {
		byKey[it.mk.key] = it.ent
	}
	require.Contains(t, byKey, "K")
	require.Equal(t, runK, byKey["K"].runID)
	require.False(t, byKey["K"].tombstoned, "idem.snap K")
	require.Contains(t, byKey, "J")
	require.Equal(t, runJ, byKey["J"].runID)
	require.True(t, byKey["J"].tombstoned, "idem.snap J")

	// a truncate to the commit point rebuilds the same state from idem.snap.
	_, _, _, err = f2.Fence()
	require.NoError(t, err)
	require.NoError(t, f2.TruncateWAL(1, 5, recs[3].PrefixHash))
	require.NoError(t, f2.RebuildFromWAL(5))
	f2.Unfence(1)
	for _, c := range []struct {
		key string
		run ulid.ULID
		st  IdemClaimStatus
	}{
		{key: "K", run: runK, st: IdemClaimExists},
		{key: "J", run: runJ, st: IdemClaimTombstone},
		{key: "X", run: runX, st: IdemClaimExists},
	} {
		id, st, err := f2.LookupContext(ctx, "acct", c.key)
		require.NoError(t, err)
		require.Equal(t, c.st, st, c.key)
		require.Equal(t, c.run, id, c.key)
	}
}

// Close must wait for a ReclaimWAL that writes idem.snap.tmp.  the caller of
// Close can remove the shard directory after Close returns.
func TestIdemCloseWaitsForReclaimWAL(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
	}, nil)
	hookFS := &idemSnapSyncHookFS{
		FileStore: sim.NewSimFS(sim.NewRand(3)),
	}
	f, coord := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), hookFS)
	defer func() { _ = coord.Close() }()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))

	closeDone := make(chan error, 1)
	closedDuringWrite := false
	hookFS.onTmpSync = func() {
		go func() { closeDone <- f.Close() }()
		deadline := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(deadline) {
			if f.rt.Closed() {
				closedDuringWrite = true
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	reclaimErr := f.ReclaimWAL()
	require.False(t, closedDuringWrite, "Close returned while ReclaimWAL wrote idem.snap.tmp")
	require.NoError(t, reclaimErr)
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after ReclaimWAL")
	}
	names, err := hookFS.List()
	require.NoError(t, err)
	require.NotContains(t, names, idemSnapTmpFilename)
}

// idem.snap at a commit point below the WAL tip must carry the term and the
// prefix hash of the record at that commit point.
func TestIdemSnapshotStampsRecordAtSafeLSN(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	recs := idemPrimaryRecords(t, clk, []idemTestClaim{
		{key: "K", run: idemTestRun(1)},
		{key: "J", run: idemTestRun(2)},
	}, nil)
	require.NotEqual(t, recs[0].PrefixHash, recs[1].PrefixHash)
	f, coord := openIdemFollower(t, clk, sim.NewSimFS(sim.NewRand(2)), sim.NewSimFS(sim.NewRand(3)))
	defer func() {
		_ = f.Close()
		_ = coord.Close()
	}()
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	// LSN 2 commits.  LSN 3 is the durable WAL tip and is not committed.
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
	require.Equal(t, uint64(3), f.DurableLSN())
	require.NoError(t, f.ReclaimWAL())

	term, snapLSN, prefixHash, _, err := f.readDiskSnapshotFileLocked(idemSnapFilename)
	require.NoError(t, err)
	require.Equal(t, uint64(2), snapLSN)
	require.Equal(t, recs[0].Term, term)
	require.Equal(t, recs[0].PrefixHash, prefixHash)
}

// a restarted follower replays a claim for K and two tombstones for K, all
// above the persisted commit point.  the commit point then moves to a point
// between the claim and the first tombstone.  idem.snap at that point must
// contain the claim.
func TestIdemReplayKeepsVersionsAboveCommitPoint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	p, recsPtr := newIdemPrimary(t, clk)
	runK := idemTestRun(1)
	for _, c := range []idemTestClaim{
		{key: "K", run: runK},
		{key: "A", run: idemTestRun(2)},
		{key: "B", run: idemTestRun(3)},
	} {
		_, _, err := p.Claim(ctx, "acct", c.key, c.run, 24*time.Hour)
		require.NoError(t, err)
	}
	now := clk.NowMS()
	require.NoError(t, p.TombstoneWithRunID(ctx, "acct", "K", runK, now+(23*time.Hour).Milliseconds()))
	require.NoError(t, p.TombstoneWithRunID(ctx, "acct", "K", runK, now+(22*time.Hour).Milliseconds()))
	recs := *recsPtr
	require.Len(t, recs, 5)
	require.Equal(t, uint64(6), recs[4].LSN)

	walFS := sim.NewSimFS(sim.NewRand(2))
	snapFS := sim.NewSimFS(sim.NewRand(3))
	f, coord := openIdemFollower(t, clk, walFS, snapFS)
	_, err := f.AppendTermBarrier(1)
	require.NoError(t, err)
	f.Unfence(1)
	// LSN 2 to 6 are durable and none of them is committed.
	require.NoError(t, f.ApplyReplicatedWithCommit(recs, 1))
	_ = f.Close()
	_ = coord.Close()

	f2, coord2 := openIdemFollower(t, clk, walFS, snapFS)
	defer func() {
		_ = f2.Close()
		_ = coord2.Close()
	}()
	require.Equal(t, uint64(6), f2.DurableLSN())
	require.Equal(t, f2.CommittedLSN(), f2.AppliedLSN())
	require.Less(t, f2.CommittedLSN(), uint64(2))
	f2.Unfence(1)
	f2.SetCommittedLSN(3)
	require.NoError(t, f2.ReclaimWAL())

	_, snapLSN, _, items, err := f2.readDiskSnapshotFileLocked(idemSnapFilename)
	require.NoError(t, err)
	require.Equal(t, uint64(3), snapLSN)
	var found bool
	for _, it := range items {
		if it.mk.key == "K" {
			found = true
			require.Equal(t, runK, it.ent.runID)
			require.False(t, it.ent.tombstoned)
		}
	}
	require.True(t, found, "idem.snap at LSN 3 has no claim K")
}
