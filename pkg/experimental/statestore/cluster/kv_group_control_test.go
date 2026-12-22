package cluster

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

const kvInstallReclaimPart partition.PartitionID = 42

type kvInstallReclaimFixture struct {
	src    *KVGroup
	dst    *KVGroup
	chunks []PartSnapInstallReq
	pins   int64
}

func newKVInstallReclaimFixture(t *testing.T, chunkBytes uint32, deferApply bool) *kvInstallReclaimFixture {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))

	src, _, _ := openTestKVGroupPair(t, 941, false, false, clk)
	_, err := src.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, src.InitPartition(ctx, kvInstallReclaimPart, 2))
	srcTbl := makeKVGroupTestTable(941, kvInstallReclaimPart)
	row := srcTbl.Partitions[kvInstallReclaimPart]
	row.OwnershipEpoch = 2
	srcTbl.Partitions[kvInstallReclaimPart] = row
	require.NoError(t, src.SyncPartitionsFromTable(srcTbl))
	srcPart := src.partition(kvInstallReclaimPart)
	require.NotNil(t, srcPart)
	for i := range 8 {
		_, err := srcPart.tbl.Set(ctx, kvstore.SetReq{
			Key:   makeDirKey(t, byte(kvInstallReclaimPart), kvstore.KindValue, "reclaim", "d", fmt.Sprintf("k-%02d", i)),
			Value: []byte(strings.Repeat("v", 256)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}

	dst, _, _ := openTestKVGroupPair(t, 942, false, deferApply, clk)
	_, err = dst.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, dst.InitPartition(ctx, kvInstallReclaimPart, 1))
	if deferApply {
		require.NoError(t, dst.FlushPendingReplicatedContext(ctx))
	}
	pins := dst.memDB.PinnedCount()

	read := PartSnapReadReq{
		PartitionID:    kvInstallReclaimPart,
		OwnershipEpoch: 2,
		MaxBytes:       chunkBytes,
	}
	var chunks []PartSnapInstallReq
	for {
		resp, rerr := src.ReadPartitionSnapshotChunk(ctx, read)
		require.NoError(t, rerr)
		read.SnapID = resp.SnapID
		chunks = append(chunks, PartSnapInstallReq{
			PartitionID:   kvInstallReclaimPart,
			ExpectedEpoch: 2,
			TargetGen:     5,
			SnapID:        resp.SnapID,
			SnapSeq:       resp.SnapSeq,
			ChunkIndex:    uint64(len(chunks)),
			Entries:       resp.Entries,
			Final:         resp.Done,
		})
		if resp.Done {
			break
		}
		read.Cursor = resp.NextCursor
	}
	return &kvInstallReclaimFixture{
		src:    src,
		dst:    dst,
		chunks: chunks,
		pins:   pins,
	}
}

func (f *kvInstallReclaimFixture) reclaim(t *testing.T, below partition.OwnershipEpoch) {
	t.Helper()
	resp, err := f.dst.ReclaimPartition(context.Background(), PartReclaimReq{
		PartitionID:       kvInstallReclaimPart,
		ReclaimBelowEpoch: below,
	})
	require.NoError(t, err)
	require.True(t, resp.Reclaimed)
}

func (f *kvInstallReclaimFixture) requireNoStagingLeak(t *testing.T) {
	t.Helper()
	f.dst.partMigMu.Lock()
	require.Empty(t, f.dst.partSnapInstalls)
	f.dst.partMigMu.Unlock()
	require.Equal(t, f.pins, f.dst.memDB.PinnedCount(), "importer pin must be released with zero leaks")
}

// TestKVGroupReclaimKeepsNewerInstallAndFencesStale verifies:
//   - An idempotent/replayed KV reclaim below epoch 2 between chunks of a newer
//     epoch-2 bounce-back install MUST preserve the epoch-2 staging buffer so
//     the move completes without restarting or dropping chunks.
//   - A reclaim below epoch 3 still aborts a stale epoch-2 install and fences
//     subsequent chunks with ErrPartReclaimed.
//   - Reclaiming an absent partition durably records ReclaimedBelowEpoch so a
//     late install of a strictly older epoch is rejected with ErrPartReclaimed.
func TestKVGroupReclaimKeepsNewerInstallAndFencesStale(t *testing.T) {
	t.Run("repeated_reclaim_between_chunks_preserves_newer_epoch_install", func(t *testing.T) {
		f := newKVInstallReclaimFixture(t, 512, true)
		require.Greater(t, len(f.chunks), 2, "must span multiple snapshot chunks")

		// Reclaim epoch-1 copy and flush so part == nil on dst.
		f.reclaim(t, 2)
		require.NoError(t, f.dst.FlushPendingReplicatedContext(context.Background()))
		require.Nil(t, f.dst.partition(kvInstallReclaimPart))

		// Stream chunk 0 of the bounce-back epoch-2 install, then replay the
		// idempotent ReclaimPartition(below=2) BEFORE chunk 1 arrives.
		for i, c := range f.chunks {
			_, err := f.dst.StagePartitionSnapshotChunk(context.Background(), c)
			require.NoError(t, err)
			if i == 0 {
				f.reclaim(t, 2)
			}
		}

		p := f.dst.partition(kvInstallReclaimPart)
		require.NotNil(t, p)
		require.Equal(t, uint64(2), p.rawEng.Meta().OwnershipEpoch)
		require.Equal(t, uint64(f.chunks[0].SnapSeq), p.rawEng.Meta().AppliedPartitionSeq)
		f.requireNoStagingLeak(t)
	})

	t.Run("reclaim_higher_epoch_aborts_stale_install", func(t *testing.T) {
		f := newKVInstallReclaimFixture(t, 512, true)
		require.Greater(t, len(f.chunks), 2)

		f.reclaim(t, 2)
		require.NoError(t, f.dst.FlushPendingReplicatedContext(context.Background()))

		_, err := f.dst.StagePartitionSnapshotChunk(context.Background(), f.chunks[0])
		require.NoError(t, err)

		// Reclaim below epoch 3 MUST abort the stale epoch-2 staging buffer and
		// record tombstone epoch 3 so chunk 1 is rejected with ErrPartReclaimed.
		f.reclaim(t, 3)
		f.requireNoStagingLeak(t)

		_, err = f.dst.StagePartitionSnapshotChunk(context.Background(), f.chunks[1])
		require.ErrorIs(t, err, ErrPartReclaimed)
	})

	t.Run("reclaim_absent_partition_records_tombstone_against_late_old_install", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))
		dst, _, _ := openTestKVGroupPair(t, 943, false, false, clk)
		_, err := dst.AppendTermBarrier(1)
		require.NoError(t, err)
		require.Nil(t, dst.partition(kvInstallReclaimPart))

		// Reclaim a partition that is not present on dst yet.
		resp, err := dst.ReclaimPartition(ctx, PartReclaimReq{
			PartitionID:       kvInstallReclaimPart,
			ReclaimBelowEpoch: 3,
		})
		require.NoError(t, err)
		require.True(t, resp.Reclaimed)
		require.Equal(t, partition.OwnershipEpoch(3), dst.reclaimedBelowFor(kvInstallReclaimPart))

		// A late install at epoch 2 MUST now be rejected with ErrPartReclaimed.
		_, err = dst.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   kvInstallReclaimPart,
			ExpectedEpoch: 2,
			TargetGen:     1,
			SnapID:        99,
			SnapSeq:       1,
			ChunkIndex:    0,
			Final:         true,
		})
		require.ErrorIs(t, err, ErrPartReclaimed)
	})
}

// TestKVGroupInstallDetachedWhileInUseAbortsAndReleasesPins verifies that if a
// concurrent reclaim (higher epoch) or group reset detaches a KV snapshot
// install buffer while it is in use, the installer detects detachment before
// Finish, fails closed with ErrNeedCatchup without committing, and aborts its
// importer so zero importer pins leak.
func TestKVGroupInstallDetachedWhileInUseAbortsAndReleasesPins(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove func(g *KVGroup)
	}{
		{
			name: "reclaim_above_install_epoch",
			remove: func(g *KVGroup) {
				g.partMigMu.Lock()
				aborted := g.clearPartSnapInstallsBelowEpochLocked(kvInstallReclaimPart, 3)
				g.partMigMu.Unlock()
				abortPartSnapInstallBuffers(aborted)
			},
		},
		{
			name: "target_gen_advance",
			remove: func(g *KVGroup) {
				g.advanceStagingGen(kvInstallReclaimPart, nil, 99, true)
			},
		},
		{
			name: "group_reset",
			remove: func(g *KVGroup) {
				g.closeAllMigrationSessions()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKVInstallReclaimFixture(t, 1<<20, true)
			require.Len(t, f.chunks, 1)

			f.reclaim(t, 2)
			require.NoError(t, f.dst.FlushPendingReplicatedContext(context.Background()))

			calls := 0
			_, err := f.dst.StagePartitionSnapshotChunkWithVerify(context.Background(), f.chunks[0], func() error {
				calls++
				if calls == 2 {
					tc.remove(f.dst)
				}
				return nil
			})
			require.Equal(t, 2, calls)
			require.ErrorIs(t, err, ErrNeedCatchup)
			require.Nil(t, f.dst.partition(kvInstallReclaimPart), "detached install must never commit")
			f.requireNoStagingLeak(t)
		})
	}
}

// TestKVGroupReclaimAbsentPartitionTombstoneSurvivesCrashAndReopen verifies P0:
// when KVGroup.applyControlEntryToEngine applies kvPartOpReclaim with part == nil,
// it durably persists the partition tombstone in Pebble BEFORE advancing group
// applied LSN so a crash + reopen without WAL replay still rejects delayed
// SnapInstall(Epoch < reclaimBelowEpoch) with ErrPartReclaimed.
func TestKVGroupReclaimAbsentPartitionTombstoneSurvivesCrashAndReopen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))
	const groupID uint32 = 944

	pfs := vfs.NewMem()
	pool1, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           "kvpool",
		FS:            pfs,
		Class:         pebblepool.ClassKV,
		NumDBs:        1,
		MemTableBytes: 1 << 20,
		Clock:         clk,
	})
	require.NoError(t, err)
	db1 := pool1.DBForGroup(groupID)

	wfs := sim.NewSimFS(sim.NewRand(9441))
	metaFS := sim.NewSimFS(sim.NewRand(9442))
	w1, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc1 := wal.NewNodeWALCoordinator(w1, clk)

	g1, err := OpenKVGroup(KVGroupConfig{
		GroupID:     groupID,
		NodeID:      "n1",
		Clock:       clk,
		WALCoord:    wc1,
		WAL:         w1,
		MetaFS:      metaFS,
		PebbleDB:    db1,
		PebbleFS:    pfs,
		SnapshotDir: fmt.Sprintf("shard-%d/kv", groupID),
	})
	require.NoError(t, err)
	_, err = g1.AppendTermBarrier(1)
	require.NoError(t, err)
	require.Nil(t, g1.partition(kvInstallReclaimPart))

	resp, err := g1.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       kvInstallReclaimPart,
		ReclaimBelowEpoch: 4,
	})
	require.NoError(t, err)
	require.True(t, resp.Reclaimed)
	reclaimLSN := g1.AppliedLSN()
	require.NoError(t, db1.FlushContext(ctx))

	pm, found, err := db1.ReadPartitionMeta(groupID, kvInstallReclaimPart)
	require.NoError(t, err)
	require.True(t, found, "absent-partition reclaim must persist durable tombstone in Pebble")
	require.Equal(t, pebblepool.StateDeleted, pm.State)
	require.Equal(t, uint64(4), pm.ReclaimedBelowEpoch)
	gm, gFound, err := db1.ReadGroupMeta(groupID)
	require.NoError(t, err)
	require.True(t, gFound)
	require.Equal(t, reclaimLSN, gm.AppliedGroupLSN, "AppliedGroupLSN must be at reclaimLSN so reopen skips WAL replay")

	require.NoError(t, g1.Close())
	require.NoError(t, wc1.Close())
	require.NoError(t, w1.Close())
	require.NoError(t, pool1.Close())

	// Reopen Pebble + WAL on the same filesystems. Because Pebble's
	// GroupAppliedLSN already equals reclaimLSN, OpenKVGroup skips replaying
	// kvPartOpReclaim from the WAL and MUST recover ReclaimedBelowEpoch=4
	// strictly from the durable Pebble partition tombstone.
	pool2, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           "kvpool",
		FS:            pfs,
		Class:         pebblepool.ClassKV,
		NumDBs:        1,
		MemTableBytes: 1 << 20,
		Clock:         clk,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool2.Close() })
	db2 := pool2.DBForGroup(groupID)

	w2, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w2.Close() })
	wc2 := wal.NewNodeWALCoordinator(w2, clk)
	t.Cleanup(func() { _ = wc2.Close() })

	g2, err := OpenKVGroup(KVGroupConfig{
		GroupID:     groupID,
		NodeID:      "n1",
		Clock:       clk,
		WALCoord:    wc2,
		WAL:         w2,
		MetaFS:      metaFS,
		PebbleDB:    db2,
		PebbleFS:    pfs,
		SnapshotDir: fmt.Sprintf("shard-%d/kv", groupID),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = g2.Close() })
	_, err = g2.AppendTermBarrier(2)
	require.NoError(t, err)

	require.Equal(t, partition.OwnershipEpoch(4), g2.reclaimedBelowFor(kvInstallReclaimPart))
	_, err = g2.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   kvInstallReclaimPart,
		ExpectedEpoch: 3,
		TargetGen:     1,
		SnapID:        77,
		SnapSeq:       1,
		ChunkIndex:    0,
		Final:         true,
	})
	require.ErrorIs(t, err, ErrPartReclaimed, "persisted tombstone must reject delayed SnapInstall after restart")
}

// TestKVGroupReclaimFollowerDetachesStagingAndPersistsTombstone verifies P0:
// when an RF3 follower applies a replicated kvPartOpReclaim (with part == nil),
// it immediately detaches and aborts stale staging buffers (< reclaimBelowEpoch),
// releases importer pins, and persists the durable partition tombstone.
func TestKVGroupReclaimFollowerDetachesStagingAndPersistsTombstone(t *testing.T) {
	ctx := context.Background()
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     1,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
	})
	t.Cleanup(tc.close)

	tbl := tc.coord.Table()
	require.Len(t, tbl.KVShardIDs, 1)
	gid := tbl.KVShardIDs[0]
	sr := tbl.Shards[gid]

	pri := tc.nodes[sr.Primary].KVGroup(gid)
	require.NotNil(t, pri)

	var fol *KVGroup
	for _, nid := range sr.Replicas {
		if nid != sr.Primary {
			fol = tc.nodes[nid].KVGroup(gid)
			break
		}
	}
	require.NotNil(t, fol)

	const absentPart partition.PartitionID = 777
	require.Nil(t, pri.partition(absentPart))
	require.Nil(t, fol.partition(absentPart))

	// Simulate a stale epoch-2 staging buffer left behind on the follower (e.g.
	// from when this replica was previously primary before step-down) holding a
	// real MemPartitionImporter pin.
	basePins := fol.memDB.PinnedCount()
	imp, err := fol.memDB.NewMemPartitionImporter(ctx, gid, absentPart)
	require.NoError(t, err)
	require.Equal(t, basePins+1, fol.memDB.PinnedCount())

	fol.partMigMu.Lock()
	if fol.partSnapInstalls == nil {
		fol.partSnapInstalls = make(map[partSnapInstallKey]*partSnapInstallBuffer)
	}
	fol.partSnapInstalls[partSnapInstallKey{partID: absentPart, snapID: 55}] = &partSnapInstallBuffer{
		epoch:       2,
		targetGen:   1,
		memImporter: imp,
	}
	fol.partMigMu.Unlock()

	// Primary reclaims absentPart below epoch 3; wait for follower apply.
	resp, err := pri.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       absentPart,
		ReclaimBelowEpoch: 3,
	})
	require.NoError(t, err)
	require.True(t, resp.Reclaimed)
	targetLSN := pri.CommittedLSN()

	require.Eventually(t, func() bool {
		return fol.AppliedLSN() >= targetLSN
	}, 5*time.Second, 10*time.Millisecond, "follower must apply replicated kvPartOpReclaim")

	fol.partMigMu.Lock()
	require.Empty(t, fol.partSnapInstalls, "follower must detach stale staging buffer on kvPartOpReclaim")
	fol.partMigMu.Unlock()
	require.Equal(t, basePins, fol.memDB.PinnedCount(), "follower must abort importer and release pin")
	require.Equal(t, partition.OwnershipEpoch(3), fol.reclaimedBelowFor(absentPart))

	pm, found, err := fol.memDB.ReadPartitionMeta(gid, absentPart)
	require.NoError(t, err)
	require.True(t, found, "follower must persist durable partition tombstone on absent reclaim")
	require.Equal(t, pebblepool.StateDeleted, pm.State)
	require.Equal(t, uint64(3), pm.ReclaimedBelowEpoch)
}

// TestKVGroupReclaimAlreadyReclaimedDeferredApplyRaisesEpochAndAbortsStaging
// verifies P1: under DeferEngineApply=true, when part is still in g.partitions
// with part.reclaimed == true at E1 and a higher-epoch reclaim E2 > E1 arrives
// while a staging install exists, ReclaimPartition MUST NOT early-return: it
// must check TargetGen, detach & abort stale staging buffers, and commit
// kvPartOpReclaim(E2) so the durable tombstone advances to E2.
func TestKVGroupReclaimAlreadyReclaimedDeferredApplyRaisesEpochAndAbortsStaging(t *testing.T) {
	ctx := context.Background()
	f := newKVInstallReclaimFixture(t, 512, true)
	require.Greater(t, len(f.chunks), 2)

	// Reclaim below E1=2 WITHOUT flushing deferred apply so part stays in
	// g.partitions with part.reclaimed == true.
	f.reclaim(t, 2)
	part := f.dst.partition(kvInstallReclaimPart)
	require.NotNil(t, part, "deferred apply must still hold reclaimed partition in map")
	part.mu.RLock()
	require.True(t, part.reclaimed)
	part.mu.RUnlock()

	// Stage chunk 0 of an epoch-3 install (3 >= 2, allowed while E1=2).
	chunk0 := f.chunks[0]
	chunk0.ExpectedEpoch = 3
	chunk0.TargetGen = 10
	_, err := f.dst.StagePartitionSnapshotChunk(ctx, chunk0)
	require.NoError(t, err)
	require.Greater(t, f.dst.memDB.PinnedCount(), f.pins, "epoch-3 staging buffer must hold an importer pin")

	// Stale TargetGen must be rejected even when part.reclaimed == true.
	_, err = f.dst.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       kvInstallReclaimPart,
		ReclaimBelowEpoch: 4,
		TargetGen:         9,
	})
	require.ErrorIs(t, err, ErrPartStaleEpoch)

	// Reclaim below E2=4 while part.reclaimed == true MUST detach & abort the
	// epoch-3 staging buffer and commit kvPartOpReclaim(4).
	resp, err := f.dst.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       kvInstallReclaimPart,
		ReclaimBelowEpoch: 4,
		TargetGen:         10,
	})
	require.NoError(t, err)
	require.True(t, resp.Reclaimed)
	f.requireNoStagingLeak(t)
	require.Equal(t, partition.OwnershipEpoch(4), f.dst.reclaimedBelowFor(kvInstallReclaimPart))

	// Flush deferred apply and confirm durable tombstone reached E2=4.
	require.NoError(t, f.dst.FlushPendingReplicatedContext(ctx))
	pm, found, err := f.dst.memDB.ReadPartitionMeta(942, kvInstallReclaimPart)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(4), pm.ReclaimedBelowEpoch)

	// Late epoch-3 chunk 1 is now fenced with ErrPartReclaimed.
	chunk1 := f.chunks[1]
	chunk1.ExpectedEpoch = 3
	chunk1.TargetGen = 10
	_, err = f.dst.StagePartitionSnapshotChunk(ctx, chunk1)
	require.ErrorIs(t, err, ErrPartReclaimed)
}
