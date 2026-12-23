package cluster

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestQueueGroupAdvanceStagingGenWhileInstallInUse verifies Bug #1:
//  1. QueueGroup.advanceStagingGen detaches ONLY strictly older TargetGen
//     installs (< gen), preserving installs at targetGen >= gen.
//  2. QueueGroup.advanceStagingGen NEVER aborts an inUse install buffer
//     concurrently; the active installer detects detachment before Finish,
//     fails closed with ErrNeedCatchup, and self-aborts cleanly in
//     ReleaseInstall with zero race and zero leaked importer pins or stage dirs.
func TestQueueGroupAdvanceStagingGenWhileInstallInUse(t *testing.T) {
	t.Run("preserves_newer_gen_and_defers_inuse_abort", func(t *testing.T) {
		f := newInstallReclaimGroup(t, 1<<20)
		f.reclaim(t)
		require.NoError(t, f.group.PersistAndApplyCommitted())
		basePins := f.group.memDB.PinnedCount()

		// Register two staging buffers on installReclaimPart:
		//  - snapID=101 at targetGen=2, checked out inUse=true
		//  - snapID=102 at targetGen=5, idle (inUse=false)
		impOld, err := f.group.memDB.NewMemPartitionImporter(t.Context(), f.group.groupID, installReclaimPart)
		require.NoError(t, err)
		impNew, err := f.group.memDB.NewMemPartitionImporter(t.Context(), f.group.groupID, installReclaimPart)
		require.NoError(t, err)
		require.Equal(t, basePins+2, f.group.memDB.PinnedCount())

		keyOld := partSnapInstallKey{PartID: installReclaimPart, SnapID: 101}
		bufOld := &qPartSnapInstallBuffer{
			SnapInstallBase: partSnapInstallBase{
				Epoch:     2,
				TargetGen: 2,
			},
			partID:      installReclaimPart,
			memImporter: impOld,
		}
		keyNew := partSnapInstallKey{PartID: installReclaimPart, SnapID: 102}
		bufNew := &qPartSnapInstallBuffer{
			SnapInstallBase: partSnapInstallBase{
				Epoch:     2,
				TargetGen: 5,
			},
			partID:      installReclaimPart,
			memImporter: impNew,
		}

		now := f.group.clock.MonoNow()
		require.NoError(t, f.group.partMig.RegisterInstall(keyOld, bufOld, now, nil))
		require.NoError(t, f.group.partMig.RegisterInstall(keyNew, bufNew, now, nil))
		// Release bufNew to idle while keeping bufOld inUse == true.
		f.group.partMig.ReleaseInstall(keyNew, bufNew, now, false)

		// Advance stagingGen to 3: must detach bufOld (< 3) WITHOUT aborting it
		// while inUse, and MUST preserve bufNew (targetGen 5 >= 3)!
		f.group.advanceStagingGen(installReclaimPart, nil, 3, true)

		require.False(t, f.group.partMig.IsInstallAttached(keyOld, bufOld), "older gen buffer must be detached")
		require.True(t, f.group.partMig.IsInstallAttached(keyNew, bufNew), "targetGen >= new gen buffer must be preserved")
		// bufOld was inUse so its importer pin is STILL held until ReleaseInstall!
		require.Equal(t, basePins+2, f.group.memDB.PinnedCount(), "inUse buffer must NOT be aborted during advanceStagingGen")

		// Release bufOld: sees detachment and self-aborts cleanly off-lock.
		f.group.partMig.ReleaseInstall(keyOld, bufOld, now, false)
		require.Equal(t, basePins+1, f.group.memDB.PinnedCount(), "bufOld pin must release on ReleaseInstall")

		// Clean up preserved bufNew.
		f.group.partMig.DetachAndAbortInstall(keyNew, bufNew)
		require.Equal(t, basePins, f.group.memDB.PinnedCount(), "all pins must return to baseline")
	})

	t.Run("real_stage_chunk_interleaved_with_advanceStagingGen", func(t *testing.T) {
		f := newInstallReclaimGroup(t, 1<<20)
		f.reclaim(t)
		require.NoError(t, f.group.PersistAndApplyCommitted())
		calls := 0
		_, err := f.group.StagePartitionSnapshotChunkWithVerify(context.Background(), f.chunks[0], func() error {
			calls++
			if calls == 2 {
				// Advance TargetGen above f.chunks[0].TargetGen (5) while the
				// installer holds inUse == true inside snapImportMu.
				f.group.advanceStagingGen(installReclaimPart, nil, 99, true)
			}
			return nil
		})
		require.Equal(t, 2, calls)
		require.ErrorIs(t, err, ErrNeedCatchup)
		require.Nil(t, f.group.partition(installReclaimPart))
		f.requireNoStaging(t)
	})
}

// TestKVGroupCloseAllMigrationSessionsWhileInstallInUse verifies Bug #2:
// KVGroup.closeAllMigrationSessions detaches an inUse install buffer WITHOUT
// aborting it concurrently while the installer is active; when the installer
// finishes/unwinds via ReleaseInstall, it self-aborts cleanly and returns
// memDB.PinnedCount() to baseline with zero data race.
func TestKVGroupCloseAllMigrationSessionsWhileInstallInUse(t *testing.T) {
	f := newKVInstallReclaimFixture(t, 1<<20, true)
	f.reclaim(t, 2)
	require.NoError(t, f.dst.FlushPendingReplicatedContext(context.Background()))
	basePins := f.dst.memDB.PinnedCount()

	// 1. Direct inUse concurrency proof: mutate buffer while closeAllMigrationSessions runs.
	imp, err := f.dst.memDB.NewMemPartitionImporter(context.Background(), f.dst.groupID, kvInstallReclaimPart)
	require.NoError(t, err)
	require.Equal(t, basePins+1, f.dst.memDB.PinnedCount())

	key := partSnapInstallKey{PartID: kvInstallReclaimPart, SnapID: 777}
	buf := &partSnapInstallBuffer{
		SnapInstallBase: partSnapInstallBase{
			Epoch:     2,
			TargetGen: 5,
		},
		memImporter: imp,
		digest:      partgroup.NewSnapDigestState(),
	}
	now := f.dst.clock.MonoNow()
	require.NoError(t, f.dst.partMig.RegisterInstall(key, buf, now, nil))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.dst.closeAllMigrationSessions()
	}()
	// Concurrently stream into memImporter while closeAllMigrationSessions runs;
	// if closeAllMigrationSessions aborted an inUse buffer, Add would fail or race.
	require.NoError(t, buf.memImporter.Add([]byte("k-inuse"), []byte("v-inuse")))
	wg.Wait()

	require.False(t, f.dst.HasActiveMigrationSessions())
	require.Equal(t, basePins+1, f.dst.memDB.PinnedCount(), "inUse buffer must stay alive until ReleaseInstall")

	f.dst.partMig.ReleaseInstall(key, buf, f.dst.clock.MonoNow(), false)
	require.Equal(t, basePins, f.dst.memDB.PinnedCount(), "ReleaseInstall must self-abort detached buffer and release pin")

	// 2. Full StagePartitionSnapshotChunkWithVerify interrupted by closeAllMigrationSessions.
	calls := 0
	_, err = f.dst.StagePartitionSnapshotChunkWithVerify(context.Background(), f.chunks[0], func() error {
		calls++
		if calls == 2 {
			f.dst.closeAllMigrationSessions()
		}
		return nil
	})
	require.Equal(t, 2, calls)
	require.ErrorIs(t, err, ErrNeedCatchup)
	f.requireNoStagingLeak(t)
}

// TestKVGroupReadSessionClosedOnFenceUnfenceFollowerUnfreezeAndCloseOnly
// verifies Bugs #3, #4, and #5:
//   - Fence(), SetFenced(true), UnfenceFollower(), and UnfreezePartition()
//     close all KVGroup read sessions and release MemDB/Pebble snapshot pins.
//   - KVGroup.ReadPartitionSnapshotChunk handles CloseOnly=true directly for
//     both SnapID != 0 and SnapID == 0 (with/without OwnershipEpoch).
//   - Node.handlePartitionMigrationMessage(MsgPartSnapReadReq{CloseOnly: true})
//     closes KV read sessions uniformly without any *KVGroup type-switch hack.
//   - Concurrent Phase-3 RegisterRead racing with Fence/UnfenceFollower/
//     UnfreezePartition/ReclaimPartition leaves zero leaked sessions/pins.
func TestKVGroupReadSessionClosedOnFenceUnfenceFollowerUnfreezeAndCloseOnly(t *testing.T) {
	ctx := context.Background()
	const partID partition.PartitionID = 21

	openLoadedKV := func(t *testing.T, gid uint32) (*KVGroup, int64) {
		t.Helper()
		clk := sim.NewSimClock(time.Unix(1_766_850_000, 0))
		g, _, _ := openTestKVGroupPair(t, gid, false, false, clk)
		_, err := g.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, g.InitPartition(ctx, partID, 1))
		tbl := makeKVGroupTestTable(gid, partID)
		require.NoError(t, g.SyncPartitionsFromTable(tbl))
		p := g.partition(partID)
		require.NotNil(t, p)
		for i := range 10 {
			_, err := p.tbl.Set(ctx, kvstore.SetReq{
				Key:   makeDirKey(t, byte(partID), kvstore.KindValue, "readclose", "d", fmt.Sprintf("k-%02d", i)),
				Value: []byte(strings.Repeat("x", 128)),
			})
			require.NoError(t, err)
		}
		return g, g.memDB.PinnedCount()
	}

	openReadSession := func(t *testing.T, g *KVGroup, epoch partition.OwnershipEpoch) PartSnapReadResp {
		t.Helper()
		resp, err := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: epoch,
			MaxBytes:       64,
		})
		require.NoError(t, err)
		require.False(t, resp.Done, "MaxBytes=64 must keep read session open")
		require.NotZero(t, resp.SnapID)
		reads, _, _ := g.partMig.Counts()
		require.Equal(t, 1, reads)
		return resp
	}

	for _, mode := range []string{"fence", "set_fenced", "unfence_follower", "unfreeze"} {
		t.Run(mode, func(t *testing.T) {
			g, basePins := openLoadedKV(t, 951)
			openReadSession(t, g, 1)
			require.Greater(t, g.memDB.PinnedCount(), basePins)

			switch mode {
			case "fence":
				_, _, _, err := g.Fence()
				require.NoError(t, err)
			case "set_fenced":
				g.SetFenced(true)
			case "unfence_follower":
				g.UnfenceFollower(g.Term() + 1)
			case "unfreeze":
				_, err := g.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
				require.NoError(t, err)
				// Re-open session while frozen at epoch 1, then unfreeze to epoch 2.
				openReadSession(t, g, 1)
				_, err = g.UnfreezePartition(ctx, PartUnfreezeReq{
					PartitionID:   partID,
					ExpectedEpoch: 1,
					NewEpoch:      2,
				})
				require.NoError(t, err)
			}

			reads, _, _ := g.partMig.Counts()
			require.Zero(t, reads, "read session must be closed after %s", mode)
			require.Equal(t, basePins, g.memDB.PinnedCount(), "snapshot pin must return to baseline after %s", mode)
		})
	}

	t.Run("direct_close_only_snapID_and_wildcard", func(t *testing.T) {
		g, basePins := openLoadedKV(t, 952)

		// 1. Specific SnapID != 0 with matching epoch.
		r1 := openReadSession(t, g, 1)
		cResp, err := g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         r1.SnapID,
			CloseOnly:      true,
		})
		require.NoError(t, err)
		require.True(t, cResp.Done)
		reads, _, _ := g.partMig.Counts()
		require.Zero(t, reads)
		require.Equal(t, basePins, g.memDB.PinnedCount())

		// 2. Wildcard SnapID == 0 without OwnershipEpoch (epoch 0 allowed on CloseOnly).
		_ = openReadSession(t, g, 1)
		cResp, err = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID: partID,
			SnapID:      0,
			CloseOnly:   true,
		})
		require.NoError(t, err)
		require.True(t, cResp.Done)
		reads, _, _ = g.partMig.Counts()
		require.Zero(t, reads)
		require.Equal(t, basePins, g.memDB.PinnedCount())

		// 3. CloseOnly must still release resources even if group is unhealthy.
		r3 := openReadSession(t, g, 1)
		g.Runtime().RecordReadError(syscall.EIO)
		require.Error(t, g.UnhealthyError())
		cResp, err = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			SnapID:         r3.SnapID,
			CloseOnly:      true,
		})
		require.NoError(t, err)
		require.True(t, cResp.Done)
		reads, _, _ = g.partMig.Counts()
		require.Zero(t, reads)
		require.Equal(t, basePins, g.memDB.PinnedCount())
	})

	t.Run("node_rpc_close_only_both_snapID_modes", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_860_000, 0))
		c := newKVTestCluster(t, kvClusterOpts{
			numNodes:        3,
			numKVShards:     1,
			rf:              3,
			useMemEngine:    true,
			useMemTransport: true,
			clock:           clk,
			kvSweepInterval: time.Hour,
		})
		defer c.close()

		tbl := c.coord.Table()
		var kvSID uint32
		var priID string
		for _, sr := range tbl.Shards {
			if sr.Kind == ShardKindKV {
				kvSID = sr.ShardID
				priID = sr.Primary
				break
			}
		}
		require.NotZero(t, kvSID)
		priNode := c.nodes[priID]
		priKV := priNode.KVShard(kvSID)
		require.NotNil(t, priKV)

		pid := defaultKVPartitionIDForGroup(kvSID)
		p := priKV.partition(pid)
		require.NotNil(t, p)
		for i := range 8 {
			_, err := p.tbl.Set(ctx, kvstore.SetReq{
				Key:   makeDirKey(t, byte(pid), kvstore.KindValue, "rpcclose", "d", fmt.Sprintf("k-%02d", i)),
				Value: []byte(strings.Repeat("z", 128)),
			})
			require.NoError(t, err)
		}
		require.NoError(t, priKV.FlushPendingReplicatedContext(ctx))
		basePins := priKV.memDB.PinnedCount()

		// Open via Node RPC, close via Node RPC with SnapID != 0.
		openReq := EncodePartSnapReadReq(PartSnapReadReq{
			GroupID:        kvSID,
			PartitionID:    pid,
			OwnershipEpoch: 1,
			MaxBytes:       64,
		})
		respID, respBytes, err := priNode.handlePartitionMigrationMessage(ctx, MsgPartSnapReadReq, openReq)
		require.NoError(t, err)
		require.Equal(t, MsgPartSnapReadResp, respID)
		r1, err := DecodePartSnapReadResp(respBytes)
		require.NoError(t, err)
		require.NoError(t, r1.Err.Err())
		require.False(t, r1.Done)
		require.NotZero(t, r1.SnapID)

		closeSpecific := EncodePartSnapReadReq(PartSnapReadReq{
			GroupID:        kvSID,
			PartitionID:    pid,
			OwnershipEpoch: 1,
			SnapID:         r1.SnapID,
			CloseOnly:      true,
		})
		respID, respBytes, err = priNode.handlePartitionMigrationMessage(ctx, MsgPartSnapReadReq, closeSpecific)
		require.NoError(t, err)
		require.Equal(t, MsgPartSnapReadResp, respID)
		c1, err := DecodePartSnapReadResp(respBytes)
		require.NoError(t, err)
		require.NoError(t, c1.Err.Err())
		require.True(t, c1.Done)
		reads, _, _ := priKV.partMig.Counts()
		require.Zero(t, reads)
		require.Equal(t, basePins, priKV.memDB.PinnedCount())

		// Open again and close via Node RPC with SnapID == 0 (wildcard).
		_, respBytes, err = priNode.handlePartitionMigrationMessage(ctx, MsgPartSnapReadReq, openReq)
		require.NoError(t, err)
		r2, err := DecodePartSnapReadResp(respBytes)
		require.NoError(t, err)
		require.NoError(t, r2.Err.Err())
		require.False(t, r2.Done)

		closeAll := EncodePartSnapReadReq(PartSnapReadReq{
			GroupID:     kvSID,
			PartitionID: pid,
			SnapID:      0,
			CloseOnly:   true,
		})
		_, respBytes, err = priNode.handlePartitionMigrationMessage(ctx, MsgPartSnapReadReq, closeAll)
		require.NoError(t, err)
		c2, err := DecodePartSnapReadResp(respBytes)
		require.NoError(t, err)
		require.NoError(t, c2.Err.Err())
		require.True(t, c2.Done)
		reads, _, _ = priKV.partMig.Counts()
		require.Zero(t, reads)
		require.Equal(t, basePins, priKV.memDB.PinnedCount())
	})

	t.Run("phase3_race_against_fence_unfence_unfreeze_reclaim", func(t *testing.T) {
		for _, mode := range []string{"fence", "unfence_follower", "unfreeze", "reclaim"} {
			t.Run(mode, func(t *testing.T) {
				g, basePins := openLoadedKV(t, 955)
				if mode == "unfreeze" {
					_, err := g.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
					require.NoError(t, err)
				}
				stop := make(chan struct{})
				var wg sync.WaitGroup
				for range 3 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for {
							select {
							case <-stop:
								return
							default:
								_, _ = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
									PartitionID:    partID,
									OwnershipEpoch: 1,
									MaxBytes:       64,
								})
							}
						}
					}()
				}
				time.Sleep(5 * time.Millisecond)
				switch mode {
				case "fence":
					_, _, _, _ = g.Fence()
				case "unfence_follower":
					g.UnfenceFollower(g.Term() + 1)
				case "unfreeze":
					_, err := g.UnfreezePartition(ctx, PartUnfreezeReq{
						PartitionID:   partID,
						ExpectedEpoch: 1,
						NewEpoch:      2,
					})
					require.NoError(t, err)
				case "reclaim":
					_, err := g.ReclaimPartition(ctx, PartReclaimReq{
						PartitionID:       partID,
						ReclaimBelowEpoch: 2,
					})
					require.NoError(t, err)
				}
				close(stop)
				wg.Wait()

				reads, _, _ := g.partMig.Counts()
				require.Zero(t, reads, "no epoch-1 read session may survive %s", mode)
				if mode != "reclaim" {
					require.Equal(t, basePins, g.memDB.PinnedCount(), "pins must return to baseline after %s", mode)
				}
			})
		}
	})
}

// TestKVGroupNodePeriodicEvictsExpiredMigrationSessionsPrimaryAndFollower
// verifies Bug #6 and Global Rules #1, #2, #5:
//   - On a real RF3 Node cluster with ZERO TTL keys (HasSweepableData() == false),
//     abandoned migration sessions on BOTH Primary (read session) and Follower
//     (staging install buffer) are evicted by the production sweepMountedKVShards
//     tick via kvMigDirty once partSnapSessionIdleTTL elapses.
//   - Counts() returns to (0, 0, 0), memDB.PinnedCount() returns to baseline on
//     both Primary and Follower, and subsequent idle sweepMountedKVShards ticks
//     visit 0 shards (kvSweepVisitedShards == 0, kvMigDirty.Len() == 0).
func TestKVGroupNodePeriodicEvictsExpiredMigrationSessionsPrimaryAndFollower(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_870_000, 0))
	c := newKVTestCluster(t, kvClusterOpts{
		numNodes:        3,
		numKVShards:     1,
		rf:              3,
		useMemEngine:    true,
		useMemTransport: true,
		clock:           clk,
		leaseTTL:        time.Hour,
		maxDrift:        time.Minute,
		kvSweepInterval: time.Hour,
	})
	defer c.close()

	tbl := c.coord.Table()
	var (
		kvSID uint32
		priID string
		folID string
	)
	for _, sr := range tbl.Shards {
		if sr.Kind == ShardKindKV {
			kvSID = sr.ShardID
			priID = sr.Primary
			for _, peer := range sr.InSync {
				if peer != priID {
					folID = peer
					break
				}
			}
			break
		}
	}
	require.NotZero(t, kvSID)
	require.NotEmpty(t, priID)
	require.NotEmpty(t, folID)

	priNode := c.nodes[priID]
	folNode := c.nodes[folID]
	priKV := priNode.KVShard(kvSID)
	folKV := folNode.KVShard(kvSID)
	require.NotNil(t, priKV)
	require.NotNil(t, folKV)

	// Write non-TTL keys so HasSweepableData() remains strictly FALSE on both
	// Primary and Follower!
	pid := defaultKVPartitionIDForGroup(kvSID)
	p := priKV.partition(pid)
	require.NotNil(t, p)
	for i := range 10 {
		_, err := p.tbl.Set(ctx, kvstore.SetReq{
			Key:   makeDirKey(t, byte(pid), kvstore.KindValue, "nottl", "d", fmt.Sprintf("k-%02d", i)),
			Value: []byte(strings.Repeat("m", 128)),
			TTL:   0,
		})
		require.NoError(t, err)
	}
	require.NoError(t, priKV.FlushPendingReplicatedContext(ctx))
	require.Eventually(t, func() bool {
		_ = priNode.PersistKVCommitsNow()
		_ = folNode.PersistKVCommitsNow()
		_, _ = priNode.ReclaimSharedWAL()
		_, _ = folNode.ReclaimSharedWAL()
		clk.Advance(10 * time.Millisecond)
		return folKV.AppliedLSN() >= priKV.AppliedLSN() &&
			!priKV.HasPendingApply() && !folKV.HasPendingApply() &&
			!priKV.HasPendingReclaim() && !folKV.HasPendingReclaim()
	}, 5*time.Second, 5*time.Millisecond)
	require.False(t, priKV.HasSweepableData(), "primary must have zero TTL sweepable data")
	require.False(t, folKV.HasSweepableData(), "follower must have zero TTL sweepable data")

	priBasePins := priKV.memDB.PinnedCount()
	folBasePins := folKV.memDB.PinnedCount()

	// 1. Abandon a read session on Primary (Done == false -> pins MemPartitionSnapshot).
	rResp, err := priKV.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		PartitionID:    pid,
		OwnershipEpoch: 1,
		MaxBytes:       64,
	})
	require.NoError(t, err)
	require.False(t, rResp.Done)
	require.True(t, priKV.HasActiveMigrationSessions())
	require.Greater(t, priKV.memDB.PinnedCount(), priBasePins)

	// 2. Abandon a staging install buffer on Follower (ChunkIndex=0, Final=false -> pins MemPartitionImporter).
	const stagedPart partition.PartitionID = 999
	_, err = folKV.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   stagedPart,
		ExpectedEpoch: 1,
		SnapID:        444,
		SnapSeq:       10,
		ChunkIndex:    0,
		Entries:       []PartSnapEntry{{Key: []byte("a"), Value: []byte("1")}},
		Final:         false,
	})
	require.NoError(t, err)
	require.True(t, folKV.HasActiveMigrationSessions())
	require.Greater(t, folKV.memDB.PinnedCount(), folBasePins)

	priCursors, priInit := make(map[uint32][]byte), make(map[uint32]bool)
	folCursors, folInit := make(map[uint32][]byte), make(map[uint32]bool)

	// Tick BEFORE TTL expiry: sessions must remain active and stay marked in partMigDirty.
	clk.Advance(10 * time.Second)
	priNode.sweepMountedKVShards(ctx, priCursors, priInit)
	folNode.sweepMountedKVShards(ctx, folCursors, folInit)
	require.True(t, priKV.HasActiveMigrationSessions())
	require.True(t, folKV.HasActiveMigrationSessions())
	require.Equal(t, 1, priNode.partMigDirty.Len(), "active non-expired primary session must stay in partMigDirty")
	require.Equal(t, 1, folNode.partMigDirty.Len(), "active non-expired follower session must stay in partMigDirty")

	// Advance clock past partSnapSessionIdleTTL and run normal production sweep ticks.
	clk.Advance(partSnapSessionIdleTTL + time.Second)
	priNode.sweepMountedKVShards(ctx, priCursors, priInit)
	folNode.sweepMountedKVShards(ctx, folCursors, folInit)

	pr, pi, pc := priKV.partMig.Counts()
	require.Equal(t, [3]int{0, 0, 0}, [3]int{pr, pi, pc}, "primary abandoned read session must be evicted")
	fr, fi, fc := folKV.partMig.Counts()
	require.Equal(t, [3]int{0, 0, 0}, [3]int{fr, fi, fc}, "follower abandoned install buffer must be evicted")
	require.False(t, priKV.HasActiveMigrationSessions())
	require.False(t, folKV.HasActiveMigrationSessions())
	require.Equal(t, priBasePins, priKV.memDB.PinnedCount(), "primary MemDB pins must return to baseline")
	require.Equal(t, folBasePins, folKV.memDB.PinnedCount(), "follower MemDB pins must return to baseline")

	// Idle ticks after eviction must do strictly O(1) zero work!
	require.Zero(t, priNode.partMigDirty.Len())
	require.Zero(t, folNode.partMigDirty.Len())
	priNode.kvSweepVisitedShards.Store(0)
	folNode.kvSweepVisitedShards.Store(0)
	priNode.sweepMountedKVShards(ctx, priCursors, priInit)
	folNode.sweepMountedKVShards(ctx, folCursors, folInit)
	require.Zero(t, priNode.kvSweepVisitedShards.Load(), "idle primary tick must visit 0 shards")
	require.Zero(t, folNode.kvSweepVisitedShards.Load(), "idle follower tick must visit 0 shards")
}

// TestQueueGroupNodePeriodicEvictsExpiredMigrationSessionsPrimaryAndFollower
// verifies P1 parity on dormant RF3 QueueGroup Nodes (Global Rules #1, #2, #5):
//   - On a real RF3 QueueGroup cluster with ZERO KV shards and dormant
//     maintenance dirty sets, abandoned migration sessions on BOTH Primary
//     (read session holding a real coldlog MovePin) and Follower (staging
//     install buffer holding a MemPartitionImporter pin) are evicted by the
//     production runQueueMaintPass tick via Node.partMigDirty once
//     partSnapSessionIdleTTL elapses.
//   - Counts() returns to (0, 0, 0), HasActiveMigrationSessions() == false,
//     partMigDirty.Len() == 0, MovePins drop to 0, MemDB pins return to
//     baseline, and subsequent idle runQueueMaintPass ticks visit 0 shards.
func TestQueueGroupNodePeriodicEvictsExpiredMigrationSessionsPrimaryAndFollower(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_766_875_000, 0))
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "qmig-leader",
		LeaderAddr: "qmig-leader",
		LeaseTTL:   time.Hour,
		MaxDrift:   time.Minute,
	})
	mt := NewMemTransport(clk)

	nodeIDs := []string{"qn1", "qn2", "qn3"}
	azs := []string{"az-a", "az-b", "az-c"}
	var initNodes []NodeRow
	for i, id := range nodeIDs {
		initNodes = append(initNodes, NodeRow{
			ID:     id,
			Addr:   id + ":9000",
			AZ:     azs[i],
			BootID: fmt.Sprintf("boot-%d", i+1),
			Voter:  true,
		})
	}
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          initNodes,
		RF:             3,
		NumRunShards:   0,
		NumIdemShards:  0,
		NumKVShards:    0,
		NumQueueShards: 1,
		LeaseTTLMS:     (time.Hour).Milliseconds(),
	})
	require.NoError(t, err)

	nodes := make(map[string]*Node, len(nodeIDs))
	for i, id := range nodeIDs {
		addr := id + ":9000"
		seedBase := uint64(8800 + i*100)
		nc := NodeConfig{
			NodeID:                  id,
			Addr:                    addr,
			AZ:                      azs[i],
			BootID:                  fmt.Sprintf("boot-%d", i+1),
			Voter:                   true,
			RF:                      3,
			Clock:                   clk,
			Coordinator:             coord,
			Transport:               mt.Client(addr),
			WALFS:                   sim.NewSimFS(sim.NewRand(seedBase)),
			ShardFSFactory:          makeKVSimShardFSFactory(seedBase + 10),
			QueueUseMemCold:         true,
			QueueUseMemColdIndex:    true,
			QueueDirectColdLeadMS:   60_000,
			ReportInterval:          50 * time.Millisecond,
			KVCommitPersistInterval: 20 * time.Millisecond,
			KVSweepInterval:         time.Hour,
			QueueLeaderInterval:     time.Hour,
			QueueMaintInterval:      time.Hour,
			RunMaintInterval:        -1,
			KeyTTL:                  24 * time.Hour,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxRuns(64),
			},
		}
		n, nerr := NewNode(nc)
		require.NoError(t, nerr)
		nodes[id] = n
		mt.Register(addr, n.HandleRPC)
		t.Cleanup(func() { _ = n.Close() })
	}
	for _, id := range nodeIDs {
		require.NoError(t, nodes[id].Start(ctx))
	}

	var qSID uint32
	var priID, folID string
	require.Eventually(t, func() bool {
		clk.Advance(5 * time.Millisecond)
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Kind != ShardKindQueue {
				continue
			}
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
			if len(sr.InSync) < 3 {
				return false
			}
			qSID = sr.ShardID
			priID = sr.Primary
			for _, peer := range sr.InSync {
				if peer != priID {
					folID = peer
					break
				}
			}
			return true
		}
		return false
	}, 10*time.Second, 10*time.Millisecond)

	priNode := nodes[priID]
	folNode := nodes[folID]
	priQG := priNode.QueueGroup(qSID)
	folQG := folNode.QueueGroup(qSID)
	require.NotNil(t, priQG)
	require.NotNil(t, folQG)

	pid, epoch := queueGroupPrimaryPart(t, priQG)
	// Write a direct-cold item so the Primary read session acquires a real coldlog MovePin.
	_, err = priQG.Enqueue(ctx, pid, epoch, makeTestEnqueueReq(
		makeTestPtr(byte(pid), 1),
		"dormant-cold-item",
		clk.NowMS()+600_000,
		[]byte(strings.Repeat("q", 512)),
	))
	require.NoError(t, err)
	require.NoError(t, priQG.FlushPendingReplicatedContext(ctx))

	// Drain initial boot/write dirty marks (including sealing the active coldlog
	// segment and WAL reclaim) so BOTH primary and follower are completely
	// dormant (HasMaintenanceWork == false) before abandoning sessions.
	require.Eventually(t, func() bool {
		clk.Advance(time.Minute)
		require.NoError(t, priNode.PersistKVCommitsNow())
		require.NoError(t, folNode.PersistKVCommitsNow())
		_, err := priNode.ReclaimSharedWAL()
		require.NoError(t, err)
		_, err = folNode.ReclaimSharedWAL()
		require.NoError(t, err)
		_, _ = priQG.RunColdGC(ctx, 0)
		_, _ = folQG.RunColdGC(ctx, 0)
		priNode.runQueueMaintPass(ctx)
		folNode.runQueueMaintPass(ctx)
		return !priQG.HasPendingApply() && !folQG.HasPendingApply() &&
			!priQG.HasPendingReclaim() && !folQG.HasPendingReclaim() &&
			!priQG.HasMaintenanceWork() && !folQG.HasMaintenanceWork() &&
			priNode.runtimeDirty.Len() == 0 && folNode.runtimeDirty.Len() == 0 &&
			priNode.reclaimDirty.Len() == 0 && folNode.reclaimDirty.Len() == 0 &&
			priNode.queueMaintDirty.Len() == 0 && folNode.queueMaintDirty.Len() == 0
	}, 5*time.Second, 10*time.Millisecond)

	priBasePins := priQG.memDB.PinnedCount()
	folBasePins := folQG.memDB.PinnedCount()

	// 1. Open and abandon a read session on Primary (stays alive past Done==true holding MovePin!).
	rResp, err := priQG.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
		PartitionID:    pid,
		OwnershipEpoch: epoch,
		MaxBytes:       1 << 20,
	})
	require.NoError(t, err)
	require.NotZero(t, rResp.SnapID)
	require.True(t, priQG.HasActiveMigrationSessions())
	require.Greater(t, priQG.memDB.PinnedCount(), priBasePins)
	priPart := priQG.partition(pid)
	require.NotNil(t, priPart)
	var pinnedSegs int
	for _, seg := range priPart.coldLog.ListSegments() {
		if seg.MovePins > 0 {
			pinnedSegs++
		}
	}
	require.Positive(t, pinnedSegs, "primary read session must hold a real coldlog MovePin")

	// 2. Abandon a chunk-0 staging install buffer on Follower (pins MemPartitionImporter).
	const stagedPart partition.PartitionID = 998
	_, err = folQG.StagePartitionSnapshotChunk(ctx, PartSnapInstallReq{
		PartitionID:   stagedPart,
		ExpectedEpoch: 1,
		SnapID:        555,
		SnapSeq:       10,
		ChunkIndex:    0,
		Entries:       nil,
		Final:         false,
	})
	require.NoError(t, err)
	require.True(t, folQG.HasActiveMigrationSessions())
	require.Greater(t, folQG.memDB.PinnedCount(), folBasePins)

	// Drain runtimeDirty & queueMaintDirty to prove eviction works purely via
	// partMigDirty on a completely dormant QueueGroup with zero maint visits!
	priNode.fanoutRuntimeDirty()
	folNode.fanoutRuntimeDirty()
	priNode.queueMaintDirty.TakeDirty(nil)
	folNode.queueMaintDirty.TakeDirty(nil)

	// Tick BEFORE TTL expiry: sessions must remain active and stay marked in partMigDirty.
	clk.Advance(10 * time.Second)
	priNode.queueMaintVisitedShards.Store(0)
	folNode.queueMaintVisitedShards.Store(0)
	priNode.runQueueMaintPass(ctx)
	folNode.runQueueMaintPass(ctx)
	require.True(t, priQG.HasActiveMigrationSessions())
	require.True(t, folQG.HasActiveMigrationSessions())
	require.Equal(t, 1, priNode.partMigDirty.Len(), "active primary QueueGroup session must stay in partMigDirty")
	require.Equal(t, 1, folNode.partMigDirty.Len(), "active follower QueueGroup session must stay in partMigDirty")
	require.Zero(t, priNode.queueMaintVisitedShards.Load(), "dormant primary QueueGroup must not run full maint pass")
	require.Zero(t, folNode.queueMaintVisitedShards.Load(), "dormant follower QueueGroup must not run full maint pass")

	// Advance clock past partSnapSessionIdleTTL and run normal production maintenance pass.
	clk.Advance(partSnapSessionIdleTTL + time.Second)
	priNode.runQueueMaintPass(ctx)
	folNode.runQueueMaintPass(ctx)

	pr, pi, pc := priQG.partMig.Counts()
	require.Equal(t, [3]int{0, 0, 0}, [3]int{pr, pi, pc}, "dormant primary QueueGroup abandoned read session must be evicted")
	fr, fi, fc := folQG.partMig.Counts()
	require.Equal(t, [3]int{0, 0, 0}, [3]int{fr, fi, fc}, "dormant follower QueueGroup abandoned install buffer must be evicted")
	require.False(t, priQG.HasActiveMigrationSessions())
	require.False(t, folQG.HasActiveMigrationSessions())
	require.Zero(t, priNode.partMigDirty.Len())
	require.Zero(t, folNode.partMigDirty.Len())
	require.Equal(t, priBasePins, priQG.memDB.PinnedCount(), "primary MemDB pins must return to baseline")
	require.Equal(t, folBasePins, folQG.memDB.PinnedCount(), "follower MemDB pins must return to baseline")
	for _, seg := range priPart.coldLog.ListSegments() {
		require.Zero(t, seg.MovePins, "coldlog MovePin must be released after periodic eviction")
	}

	// Idle maintenance pass after eviction must do strictly O(1) zero work!
	priNode.queueMaintVisitedShards.Store(0)
	folNode.queueMaintVisitedShards.Store(0)
	priNode.runQueueMaintPass(ctx)
	folNode.runQueueMaintPass(ctx)
	require.Zero(t, priNode.queueMaintVisitedShards.Load(), "idle primary QueueGroup maint pass must visit 0 shards")
	require.Zero(t, folNode.queueMaintVisitedShards.Load(), "idle follower QueueGroup maint pass must visit 0 shards")
}

// TestKVGroupUnindexedMultiChunkDuplicateRetry verifies Bug #7:
// An unindexed multi-chunk KVGroup install stream (ChunkIndex == 0 on every
// chunk) must accept an idempotent duplicate retry of chunk 1 (when
// nextChunkIndex == 2 >= 1) and reject a mismatched retry payload.
func TestKVGroupUnindexedMultiChunkDuplicateRetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_880_000, 0))
	dst, _, _ := openTestKVGroupPair(t, 961, false, false, clk)
	_, err := dst.AppendTermBarrier(1)
	require.NoError(t, err)

	const (
		partID partition.PartitionID = 61
		epoch  partition.OwnershipEpoch = 1
		snapID uint64 = 301
	)
	mkEntries := func(keys ...string) []PartSnapEntry {
		out := make([]PartSnapEntry, len(keys))
		for i, ks := range keys {
			out[i] = PartSnapEntry{Key: []byte("unidx/" + ks), Value: []byte("val-" + ks)}
		}
		return out
	}

	c0 := PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: epoch,
		SnapID:        snapID,
		SnapSeq:       6,
		ChunkIndex:    0,
		Entries:       mkEntries("k01", "k02"),
		Final:         false,
	}
	c1 := PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: epoch,
		SnapID:        snapID,
		SnapSeq:       6,
		ChunkIndex:    0, // unindexed!
		Entries:       mkEntries("k03", "k04"),
		Final:         false,
	}
	c2 := PartSnapInstallReq{
		PartitionID:   partID,
		ExpectedEpoch: epoch,
		SnapID:        snapID,
		SnapSeq:       6,
		ChunkIndex:    0, // unindexed!
		Entries:       mkEntries("k05", "k06"),
		Final:         true,
	}

	_, err = dst.InstallPartitionSnapshotChunk(ctx, c0)
	require.NoError(t, err)
	_, err = dst.InstallPartitionSnapshotChunk(ctx, c1)
	require.NoError(t, err)

	// Retry chunk 1 (nextChunkIndex is now 2, ChunkIndex is 0): MUST succeed idempotently!
	_, err = dst.InstallPartitionSnapshotChunk(ctx, c1)
	require.NoError(t, err, "unindexed multi-chunk duplicate retry of chunk 1 must succeed")

	// Final chunk 2 installs all 6 keys cleanly.
	resp, err := dst.InstallPartitionSnapshotChunk(ctx, c2)
	require.NoError(t, err)
	require.True(t, resp.SnapInstalled)
	require.Equal(t, partition.PartitionSeq(6), resp.DurableSeq)

	// Idempotent retry of final chunk 2 must also succeed.
	resp, err = dst.InstallPartitionSnapshotChunk(ctx, c2)
	require.NoError(t, err)
	require.True(t, resp.SnapInstalled)

	// Verify all 6 keys exist in the staged partition.
	p := dst.partition(partID)
	require.NotNil(t, p)
	var gotKeys int
	_, err = p.rawEng.ExportSnapshot(ctx, func(_, _ []byte) error {
		gotKeys++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 6, gotKeys)

	// Also verify a mismatched unindexed retry payload fails closed with ErrUnsortedKeys.
	const partID2 partition.PartitionID = 62
	b0 := c0
	b0.PartitionID = partID2
	b0.SnapID = 302
	_, err = dst.InstallPartitionSnapshotChunk(ctx, b0)
	require.NoError(t, err)
	b1 := c1
	b1.PartitionID = partID2
	b1.SnapID = 302
	_, err = dst.InstallPartitionSnapshotChunk(ctx, b1)
	require.NoError(t, err)
	badRetry := b1
	badRetry.Entries = []PartSnapEntry{{Key: b1.Entries[0].Key, Value: []byte("corrupted")}}
	_, err = dst.InstallPartitionSnapshotChunk(ctx, badRetry)
	require.ErrorIs(t, err, pebblepool.ErrUnsortedKeys)
	_, installs, _ := dst.partMig.Counts()
	require.Zero(t, installs)
}

// findZeroCRC32CPayload constructs a deterministic 8-byte non-empty slice whose
// Castagnoli CRC32C is exactly 0x00000000 using GF(2) linearity of CRC32C.
func findZeroCRC32CPayload() []byte {
	base := []byte{0x4b, 0x56, 0x47, 0x53, 0, 0, 0, 0}
	baseCRC := crc32.Checksum(base, kvSnapCRC32Table)
	// Build 32 basis vectors for flipping each bit of the last 4 bytes.
	var basis [32]uint32
	for bit := range 32 {
		tmp := append([]byte(nil), base...)
		tmp[4+bit/8] ^= 1 << (bit % 8)
		basis[bit] = crc32.Checksum(tmp, kvSnapCRC32Table) ^ baseCRC
	}
	// Solve M * x = baseCRC over GF(2) via Gaussian elimination.
	var mat [32]uint64 // lower 32 bits = matrix row, upper 32 bits = identity/mask
	for bit := range 32 {
		mat[bit] = uint64(basis[bit]) | (uint64(1) << (32 + bit))
	}
	var pivRow [32]int
	for i := range 32 {
		pivRow[i] = -1
	}
	row := 0
	for col := range 32 {
		piv := -1
		for r := row; r < 32; r++ {
			if (mat[r]>>col)&1 != 0 {
				piv = r
				break
			}
		}
		if piv == -1 {
			continue
		}
		mat[row], mat[piv] = mat[piv], mat[row]
		for r := range 32 {
			if r != row && (mat[r]>>col)&1 != 0 {
				mat[r] ^= mat[row]
			}
		}
		pivRow[col] = row
		row++
	}
	// Combine basis bits that cancel baseCRC.
	var x uint32
	rem := baseCRC
	for col := range 32 {
		if (rem>>col)&1 != 0 {
			r := pivRow[col]
			rem ^= uint32(mat[r])
			x ^= uint32(mat[r] >> 32)
		}
	}
	out := append([]byte(nil), base...)
	binary.LittleEndian.PutUint32(out[4:8], x)
	return out
}

// TestKVGroupFinalizeSnapshotFileRejectsNonEmptyZeroCRC verifies Bug #8:
//  1. KVGroup.FinalizeSnapshotFile rejects non-empty files with
//     expectedChecksum == 0 even when the file's Castagnoli CRC32C happens to
//     evaluate to 0x00000000.
//  2. Overwriting a finalized block file via WriteSnapshotChunk clears its
//     finalized bit so openStagedGroupSnapshot rejects it until re-finalized.
func TestKVGroupFinalizeSnapshotFileRejectsNonEmptyZeroCRC(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_890_000, 0))
	g, _, _ := openTestKVGroupPair(t, 962, false, false, clk)
	require.NoError(t, g.WipeForInstall())

	// 1. Craft a real non-empty payload whose CRC32C IS 0x00000000!
	zeroCRCPayload := findZeroCRC32CPayload()
	require.Equal(t, uint32(0), crc32.Checksum(zeroCRCPayload, kvSnapCRC32Table), "crafted payload must have CRC32C == 0")

	require.NoError(t, g.WriteSnapshotChunk(SnapshotFamilyBlock, "part-1.bin", 0, zeroCRCPayload))
	err := g.FinalizeSnapshotFile(SnapshotFamilyBlock, "part-1.bin", 0)
	require.ErrorIs(t, err, ErrInvalidMessage, "non-empty file with expectedChecksum == 0 must be rejected even if CRC == 0")

	// Empty file with expectedChecksum == 0 must still be accepted.
	require.NoError(t, g.WriteSnapshotChunk(SnapshotFamilyBlock, "empty.bin", 0, nil))
	require.NoError(t, g.FinalizeSnapshotFile(SnapshotFamilyBlock, "empty.bin", 0))

	// 2. Write + finalize manifest.bin, then overwrite via WriteSnapshotChunk:
	// finalized[manifest.bin] MUST be cleared so openStagedGroupSnapshot fails
	// until FinalizeSnapshotFile is called again.
	manBytes := partgroup.EncodeGroupManifest(kvGroupSnapManifest{SnapLSN: 0})
	require.NoError(t, g.WriteSnapshotChunk(SnapshotFamilyBlock, kvGroupSnapManifestName, 0, manBytes))
	require.NoError(t, g.FinalizeSnapshotFile(SnapshotFamilyBlock, kvGroupSnapManifestName, crc32.Checksum(manBytes, kvSnapCRC32Table)))

	// Overwrite with new bytes without finalizing: openStagedGroupSnapshot must fail!
	require.NoError(t, g.WriteSnapshotChunk(SnapshotFamilyBlock, kvGroupSnapManifestName, 0, manBytes))
	_, err = g.openStagedGroupSnapshot()
	require.Error(t, err, "overwriting a finalized file must clear its finalized status")

	// Re-finalizing succeeds and opens cleanly.
	require.NoError(t, g.FinalizeSnapshotFile(SnapshotFamilyBlock, kvGroupSnapManifestName, crc32.Checksum(manBytes, kvSnapCRC32Table)))
	opened, err := g.openStagedGroupSnapshot()
	require.NoError(t, err)
	require.NotNil(t, opened)
}

// TestKVGroupConcurrentPersistAndRemoveMemGroupSnapRace verifies Bug #9:
// Concurrent KVGroup.persistMemGroupSnap and removeMemGroupSnap calls on a
// shared MetaFS are serialized under lockrank.PartGroupMemSnap with zero data
// races, zero lockrank inversions, and intact final kvgroup.memsnap.
func TestKVGroupConcurrentPersistAndRemoveMemGroupSnapRace(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	g, _, _ := openTestKVGroupPair(t, 963, false, false, clk)
	_, err := g.AppendTermBarrier(1)
	require.NoError(t, err)
	const partID partition.PartitionID = 71
	require.NoError(t, g.InitPartition(ctx, partID, 1))
	require.NoError(t, g.SyncPartitionsFromTable(makeKVGroupTestTable(963, partID)))
	p := g.partition(partID)
	require.NotNil(t, p)
	for i := range 5 {
		_, err := p.tbl.Set(ctx, kvstore.SetReq{
			Key:   makeDirKey(t, byte(partID), kvstore.KindValue, "memsnap", "d", fmt.Sprintf("k-%d", i)),
			Value: []byte("val"),
		})
		require.NoError(t, err)
	}
	_, err = g.flushDBContext(ctx)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := range 4 {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 40 {
				if (i+j)%2 == 0 {
					_ = g.persistMemGroupSnap(ctx, g.AppliedLSN())
				} else {
					_ = g.removeMemGroupSnap()
				}
			}
		}()
	}
	wg.Wait()

	// Final persist must produce a valid, CRC-intact kvgroup.memsnap file.
	require.NoError(t, g.persistMemGroupSnap(ctx, g.AppliedLSN()))
	blob, found, err := loadKVGroupMemSnapFile(g.metaFS)
	require.NoError(t, err)
	require.True(t, found)
	man, blobs, err := partgroup.DecodeGroupMemSnap(blob)
	require.NoError(t, err)
	require.Len(t, man.Parts, 1)
	require.Equal(t, partID, man.Parts[0].PartID)
	require.NotEmpty(t, blobs[man.Parts[0].FileName])
}
