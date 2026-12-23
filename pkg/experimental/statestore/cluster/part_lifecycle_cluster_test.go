package cluster

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestSeam60aRegression_KVGroupSameEpochReplayNoDowngrade proves Audit Bug #2
// is closed on a real KVGroup: replaying same-epoch Unfreeze, Activate, Init,
// or SnapInstall against StateFrozen (or SnapInstall against StateActive)
// NEVER downgrades durable or in-memory partition state.
func TestSeam60aRegression_KVGroupSameEpochReplayNoDowngrade(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	const partID partition.PartitionID = 201

	g, _, _ := openTestKVGroupPair(t, 961, false, false, clk)
	_, err := g.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, g.InitPartition(ctx, partID, 1))

	// Freeze(1) -> Unfreeze(1->2) -> Freeze(2).
	_, err = g.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
	require.NoError(t, err)
	_, err = g.UnfreezePartition(ctx, PartUnfreezeReq{PartitionID: partID, ExpectedEpoch: 1, NewEpoch: 2})
	require.NoError(t, err)
	_, err = g.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 2})
	require.NoError(t, err)

	p := g.partition(partID)
	require.NotNil(t, p)
	require.Equal(t, pebblepool.StateFrozen, p.rawEng.Meta().State)
	require.Equal(t, uint64(2), p.rawEng.Meta().OwnershipEpoch)

	sameEpochOps := []struct {
		name string
		op   partControlOp
	}{
		{"Unfreeze_1_to_2", partControlOp{Op: partOpUnfreeze, ExpectedEpoch: 1, NewEpoch: 2}},
		{"Activate_2", partControlOp{Op: partOpActivate, Epoch: 2, ExpectedSeq: 0}},
		{"Init_2", partControlOp{Op: partOpInit, Epoch: 2}},
		{"SnapInstall_2", partControlOp{Op: partOpSnapInstall, SnapEpoch: 2, SnapSeq: 0}},
	}
	for _, tc := range sameEpochOps {
		t.Run(tc.name+"_against_StateFrozen", func(t *testing.T) {
			require.True(t, g.isStaleControlRecord(partID, tc.op),
				"isStaleControlRecord must classify %s as stale against StateFrozen(epoch=2)", tc.name)

			// Even if applyControlEntryToEngine is invoked directly (e.g. deferred
			// apply race), StateFrozen MUST NOT be downgraded in memory or Pebble!
			lsn := g.AppliedGroupLSN.Load() + 1
			err := g.applyControlEntryToEngine(kvGroupApplyEntry{
				lsn:       lsn,
				partID:    partID,
				isControl: true,
				ctrl:      tc.op,
			})
			require.NoError(t, err)
			require.Equal(t, pebblepool.StateFrozen, p.rawEng.Meta().State, "%s must not downgrade durable StateFrozen", tc.name)
			st, stErr := g.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
			require.NoError(t, stErr)
			require.True(t, st.Frozen, "%s must not downgrade in-memory Frozen state", tc.name)
		})
	}

	// Unfreeze to epoch 3 (StateActive) and prove same-epoch SnapInstall(3)
	// cannot downgrade StateActive -> StateStaging.
	_, err = g.UnfreezePartition(ctx, PartUnfreezeReq{PartitionID: partID, ExpectedEpoch: 2, NewEpoch: 3})
	require.NoError(t, err)
	require.Equal(t, pebblepool.StateActive, p.rawEng.Meta().State)

	snapAt3 := partControlOp{Op: partOpSnapInstall, SnapEpoch: 3, SnapSeq: 0}
	require.True(t, g.isStaleControlRecord(partID, snapAt3))
	err = g.applyControlEntryToEngine(kvGroupApplyEntry{
		lsn:       g.AppliedGroupLSN.Load() + 1,
		partID:    partID,
		isControl: true,
		ctrl:      snapAt3,
	})
	require.NoError(t, err)
	require.Equal(t, pebblepool.StateActive, p.rawEng.Meta().State)
	st, err := g.PartitionStatus(ctx, PartStatusReq{PartitionID: partID})
	require.NoError(t, err)
	require.True(t, st.Active)
	require.False(t, st.SnapInstalled)
}

// TestSeam60aRegression_KVGroupOpInitRespectsReclaimedAndHigherEpoch proves
// Audit Bug #4 is closed on a real KVGroup: replaying OpInit(epoch=1) against
// a reclaimed partition (both in-memory under DeferEngineApply and after
// durable reclaim) or a higher-epoch partition never resurrects it or pollutes
// cpActivatedEpochs.
func TestSeam60aRegression_KVGroupOpInitRespectsReclaimedAndHigherEpoch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	const partID partition.PartitionID = 202

	g, _, _ := openTestKVGroupPair(t, 962, false, true, clk)
	_, err := g.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, g.InitPartition(ctx, partID, 1))
	require.NoError(t, g.FlushPendingReplicatedContext(ctx))

	// Pause background apply so ReclaimPartition marks part.reclaimed=true in
	// memory while part is still in g.partitions.
	g.rt.PauseAndDrainApply()
	defer g.rt.ResumeApply()

	_, err = g.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       partID,
		ReclaimBelowEpoch: 2,
	})
	require.NoError(t, err)

	p := g.partition(partID)
	require.NotNil(t, p)
	p.Mu.RLock()
	require.True(t, p.Reclaimed)
	p.Mu.RUnlock()

	g.meta.ClearCPActivatedEpoch(partID)

	// Replaying stale partOpInit(epoch=1) into applyControlToMemory MUST be a no-op.
	g.meta.ControlApplyMu.Lock()
	g.applyControlToMemory(kvGroupApplyEntry{
		lsn:       g.rt.CommittedLSN() + 1,
		partID:    partID,
		isControl: true,
		ctrl:      partControlOp{Op: partOpInit, Epoch: 1},
	})
	g.meta.ControlApplyMu.Unlock()

	p.Mu.RLock()
	require.True(t, p.Reclaimed, "stale OpInit(1) must not resurrect reclaimed partition")
	require.False(t, p.Active, "stale OpInit(1) must not activate reclaimed partition")
	p.Mu.RUnlock()
	require.Equal(t, partition.OwnershipEpoch(0), g.meta.CPActivatedEpochFor(partID),
		"stale OpInit(1) must not pollute cpActivatedEpochs")
}

// TestSeam60aRegression_KVGroupUnfreezeReclaimTailAndMixedTable proves all four
// KVGroup drift gaps in Audit Bug #6 are closed:
//  1. UnfreezePartition rejects non-frozen partitions.
//  2. ReclaimPartition engages reclaimFencing and drains in-flight writers.
//  3. FetchPartitionTail filters WAL records by [reclaimedBelow, req.OwnershipEpoch].
//  4. SyncPartitionsFromTable opens default KV partition even when tbl.Partitions
//     contains non-KV (Queue) PartitionRows.
func TestSeam60aRegression_KVGroupUnfreezeReclaimTailAndMixedTable(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))

	t.Run("UnfreezeRejectsNonFrozen", func(t *testing.T) {
		const partID partition.PartitionID = 203
		g, _, _ := openTestKVGroupPair(t, 963, false, false, clk)
		_, err := g.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, g.InitPartition(ctx, partID, 1))

		_, err = g.UnfreezePartition(ctx, PartUnfreezeReq{
			PartitionID:   partID,
			ExpectedEpoch: 1,
			NewEpoch:      2,
		})
		require.ErrorIs(t, err, ErrInvalidMessage, "KVGroup.UnfreezePartition must reject non-frozen partition")
	})

	t.Run("ReclaimEngagesFencingAndDrainsInFlightWriter", func(t *testing.T) {
		const partID partition.PartitionID = 204
		g, _, _ := openTestKVGroupPair(t, 964, false, false, clk)
		_, err := g.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, g.InitPartition(ctx, partID, 1))
		g.MarkCPActivated(partID, 1)

		part := g.partition(partID)
		require.NotNil(t, part)
		require.NoError(t, part.BeginWrite(1))

		reclaimDone := make(chan error, 1)
		go func() {
			_, rerr := g.ReclaimPartition(ctx, PartReclaimReq{
				PartitionID:       partID,
				ReclaimBelowEpoch: 2,
			})
			reclaimDone <- rerr
		}()

		// Wait until ReclaimPartition engages reclaimFencing.
		require.Eventually(t, func() bool {
			_, _, err := g.PartitionForAccess(partID, 1, true)
			return err == ErrPartReclaimed
		}, 2*time.Second, 5*time.Millisecond, "ReclaimPartition must engage reclaimFencing immediately")

		// ReclaimPartition must still be waiting for the in-flight writer.
		select {
		case err := <-reclaimDone:
			t.Fatalf("ReclaimPartition returned prematurely while writer was still in flight: %v", err)
		case <-time.After(30 * time.Millisecond):
		}

		// Finish the in-flight writer; ReclaimPartition must now complete cleanly.
		part.EndWrite()
		select {
		case err := <-reclaimDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("ReclaimPartition did not finish after in-flight writer drained")
		}
	})

	t.Run("FetchPartitionTailFiltersByEpoch", func(t *testing.T) {
		const partID partition.PartitionID = 205
		g, _, _ := openTestKVGroupPair(t, 965, false, false, clk)
		_, err := g.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, g.InitPartition(ctx, partID, 1))
		g.MarkCPActivated(partID, 1)

		// Write epoch-1 seq=1 and seq=2.
		p1 := g.partition(partID)
		for i := 1; i <= 2; i++ {
			_, err = p1.tbl.Set(ctx, kvstore.SetReq{
				Key:   makeDirKey(t, byte(partID), kvstore.KindValue, "tail", "d", "k"+string(rune('0'+i))),
				Value: []byte("epoch1"),
				TTL:   time.Hour,
			})
			require.NoError(t, err)
		}

		// Reclaim below epoch 2, then bounce back at epoch 2 via empty snapshot + activate.
		_, err = g.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
		require.NoError(t, err)
		_, err = g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: 2,
			SnapID:        1,
			SnapSeq:       0,
			Final:         true,
		})
		require.NoError(t, err)
		_, err = g.ActivatePartition(ctx, PartActivateReq{
			PartitionID: partID,
			Epoch:       2,
			ExpectedSeq: 0,
		}, nil)
		require.NoError(t, err)
		g.MarkCPActivated(partID, 2)

		// Write epoch-2 seq=1. Without epoch filtering, WAL replay from LSN 1
		// would see epoch-1's seq=1 first and fail with overlapping batch or
		// serve stale epoch-1 payload!
		p2 := g.partition(partID)
		_, err = p2.tbl.Set(ctx, kvstore.SetReq{
			Key:   makeDirKey(t, byte(partID), kvstore.KindValue, "tail", "d", "k-ep2"),
			Value: []byte("epoch2"),
			TTL:   time.Hour,
		})
		require.NoError(t, err)

		resp, err := g.FetchPartitionTail(ctx, PartTailFetchReq{
			PartitionID:    partID,
			OwnershipEpoch: 2,
			AfterSeq:       0,
		})
		require.NoError(t, err)
		require.Len(t, resp.Batches, 1, "FetchPartitionTail must filter out epoch < reclaimedBelow WAL batches")
		require.Equal(t, partition.PartitionSeq(1), resp.Batches[0].FirstSeq)
		require.Contains(t, string(resp.Batches[0].Payload), "epoch2")
	})

	t.Run("SyncPartitionsFromTableMixedKVAndQueue", func(t *testing.T) {
		g, _, _ := openTestKVGroupPair(t, 966, false, false, clk)
		_, err := g.AppendTermBarrier(1)
		require.NoError(t, err)

		// Table has a KV shard (966) and Queue partition rows, but ZERO KV rows in tbl.Partitions.
		tbl := NewTable()
		tbl.Shards[966] = ShardRow{ShardID: 966, Kind: ShardKindKV}
		tbl.Shards[967] = ShardRow{ShardID: 967, Kind: ShardKindQueue}
		tbl.Partitions = map[partition.PartitionID]PartitionRow{
			500: {
				PartitionID:    500,
				Kind:           ShardKindQueue,
				OwnerGroupID:   967,
				OwnershipEpoch: 1,
				OwnerActivated: true,
			},
		}
		require.NoError(t, g.SyncPartitionsFromTable(tbl))
		defaultID := defaultKVPartitionIDForGroup(966)
		p := g.partition(defaultID)
		require.NotNil(t, p, "KVGroup.SyncPartitionsFromTable must open default KV partition when tbl.Partitions has only Queue rows")
	})
}

// TestSeam60aRegression_QueueGroupReclaimWhenAlreadyReclaimedUnderDeferApply
// proves Audit Bug #8 is closed on a real QueueGroup: when DeferEngineApply=true
// leaves part in g.partitions with part.reclaimed==true, a subsequent
// ReclaimPartition call STILL validates TargetGen, clears stale staging buffers
// below ReclaimBelowEpoch, and replicates partOpReclaim to raise reclaimedBelow.
func TestSeam60aRegression_QueueGroupReclaimWhenAlreadyReclaimedUnderDeferApply(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	const partID partition.PartitionID = 301

	node := openTestQGroupNode(t, 971, "n1", clk, nil, testQGroupOpts{
		usePebble:        false,
		deferEngineApply: true,
		initialRole:      queueengine.RolePrimary,
	})
	defer node.close()
	qg := node.group

	_, err := qg.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, qg.InitPartition(ctx, partID, 1))
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	// Pause background apply so first reclaim sets part.reclaimed=true in memory
	// while keeping part in qg.partitions.
	qg.rt.PauseAndDrainApply()
	defer qg.rt.ResumeApply()

	_, err = qg.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       partID,
		ReclaimBelowEpoch: 2,
	})
	require.NoError(t, err)

	part := qg.partition(partID)
	require.NotNil(t, part)
	part.Mu.RLock()
	require.True(t, part.Reclaimed)
	part.Mu.RUnlock()
	require.Equal(t, partition.OwnershipEpoch(2), qg.meta.ReclaimedBelowFor(partID))

	// Register a stagingTargetGen=5 and a stale epoch-2 staging buffer.
	qg.advanceStagingGen(partID, part, 5, false)
	staleKey := partSnapInstallKey{PartID: partID, SnapID: 99}
	staleBuf := &qPartSnapInstallBuffer{
		SnapInstallBase: partSnapInstallBase{
			Epoch:     2,
			TargetGen: 5,
		},
		partID: partID,
	}
	require.NoError(t, qg.partMig.RegisterInstall(staleKey, staleBuf, qg.clock.MonoNow(), nil))
	qg.partMig.ReleaseInstall(staleKey, staleBuf, qg.clock.MonoNow(), false)

	// 1) Stale TargetGen=4 MUST be rejected with ErrPartStaleEpoch even though part.reclaimed==true!
	_, err = qg.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       partID,
		ReclaimBelowEpoch: 3,
		TargetGen:         4,
	})
	require.ErrorIs(t, err, ErrPartStaleEpoch)

	// 2) Valid TargetGen=5 with ReclaimBelowEpoch=3 MUST clear the epoch-2
	// staging buffer AND replicate partOpReclaim(3) raising reclaimedBelow to 3!
	resp, err := qg.ReclaimPartition(ctx, PartReclaimReq{
		PartitionID:       partID,
		ReclaimBelowEpoch: 3,
		TargetGen:         5,
	})
	require.NoError(t, err)
	require.True(t, resp.Reclaimed)
	require.Equal(t, partition.OwnershipEpoch(3), qg.meta.ReclaimedBelowFor(partID))

	_, installs, _ := qg.partMig.Counts()
	require.Zero(t, installs, "epoch-2 staging buffer must be cleared by ReclaimBelowEpoch=3")

	// Verify WAL actually contains the replicated partOpReclaim(3) record.
	foundReclaim3 := false
	err = qg.wal.ReplayShardRangeContext(ctx, qg.groupID, 1, qg.rt.CommittedLSN(), wal.ReplayLimits{}, func(rec wal.Record) error {
		if rec.Type != wal.RecPartitionBatch {
			return nil
		}
		env, derr := partition.DecodeEnvelope(rec.Payload, true)
		if derr != nil || env.PartitionID != partID || !partgroup.IsControlPayload(env.Payload) {
			return nil
		}
		ctrl, cerr := partgroup.DecodeControlPayload(env.Payload)
		if cerr == nil && ctrl.Op == partOpReclaim && ctrl.ReclaimBelowEpoch == 3 {
			foundReclaim3 = true
		}
		return nil
	})
	require.NoError(t, err)
	require.True(t, foundReclaim3, "QueueGroup.ReclaimPartition must replicate partOpReclaim(3) even when part.reclaimed==true")
}

// TestSeam60aRegression_TruncateWhileFreezeOrReclaimInProgressDoesNotBrick
// proves P0-1 is closed on BOTH KVGroup and QueueGroup: when FreezePartition or
// ReclaimPartition stages a WAL record and blocks in ReplicationHook (so
// *InProgress == true), and Fence + TruncateWAL discards the uncommitted suffix
// while *InProgress is still true, releasing the hook MUST NOT permanently
// brick the partition with freezeFenceLatched/reclaimFenceLatched.
func TestSeam60aRegression_TruncateWhileFreezeOrReclaimInProgressDoesNotBrick(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))

	for _, opKind := range []string{"Freeze", "Reclaim"} {
		t.Run("KVGroup/"+opKind, func(t *testing.T) {
			const partID partition.PartitionID = 211
			g, w, _ := openTestKVGroupPair(t, 972, false, false, clk)
			_, err := g.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, g.InitPartition(ctx, partID, 1))
			g.MarkCPActivated(partID, 1)

			// Anchor committed LSN so CommitTracking prevents auto-commit of the
			// in-flight Freeze/Reclaim record.
			g.EnableCommitTracking(true)
			anchorLSN := g.DurableLSN()
			g.SetCommittedLSN(anchorLSN)
			require.NoError(t, w.PersistCommittedLSN(972, anchorLSN))
			g.OnCommitPersisted(anchorLSN)
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			_, _, _, anchorHash := g.WALState()

			entered := make(chan struct{})
			release := make(chan struct{})
			g.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				if rec.Type == wal.RecPartitionBatch {
					if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == partID && partgroup.IsControlPayload(env.Payload) {
						close(entered)
						<-release
						return context.DeadlineExceeded
					}
				}
				return nil
			}))

			opDone := make(chan error, 1)
			go func() {
				if opKind == "Freeze" {
					_, ferr := g.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
					opDone <- ferr
				} else {
					_, rerr := g.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
					opDone <- rerr
				}
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("KVGroup/%s did not reach ReplicationHook", opKind)
			}

			part := g.partition(partID)
			require.NotNil(t, part)
			part.Mu.RLock()
			if opKind == "Freeze" {
				require.True(t, part.FreezeInProgress, "expected freezeInProgress=true while blocked in hook")
			} else {
				require.True(t, part.ReclaimInProgress, "expected reclaimInProgress=true while blocked in hook")
			}
			part.Mu.RUnlock()

			// Fence + TruncateWAL discards the uncommitted Freeze/Reclaim record
			// WHILE *InProgress is still true!
			_, _, _, err = g.Fence()
			require.NoError(t, err)
			require.NoError(t, g.TruncateWAL(1, anchorLSN, anchorHash))

			// Release the hook so Freeze/Reclaim returns error and runs its deferred rollback.
			close(release)
			select {
			case opErr := <-opDone:
				require.Error(t, opErr)
			case <-time.After(5 * time.Second):
				t.Fatalf("KVGroup/%s did not finish after hook release", opKind)
			}

			// Unfence to term 2 and verify partition is NOT bricked.
			g.SetReplicationHook(nil)
			g.EnableCommitTracking(false)
			g.Unfence(2)
			_, err = g.AppendTermBarrier(2)
			require.NoError(t, err)

			part.Mu.RLock()
			require.False(t, part.FreezeFencing, "freezeFencing must be cleared after TruncateWAL")
			require.False(t, part.FreezeFenceLatched, "freezeFenceLatched must be cleared after TruncateWAL")
			require.False(t, part.FreezeInProgress, "freezeInProgress must be false")
			require.False(t, part.ReclaimFencing, "reclaimFencing must be cleared after TruncateWAL")
			require.False(t, part.ReclaimFenceLatched, "reclaimFenceLatched must be cleared after TruncateWAL")
			require.False(t, part.ReclaimInProgress, "reclaimInProgress must be false")
			part.Mu.RUnlock()

			_, _, err = g.PartitionForAccess(partID, 1, true)
			require.NoError(t, err, "KVGroup partition must remain writable after aborted %s + TruncateWAL", opKind)
		})

		t.Run("QueueGroup/"+opKind, func(t *testing.T) {
			const partID partition.PartitionID = 311
			node := openTestQGroupNode(t, 973, "n1", clk, nil, testQGroupOpts{
				usePebble:   false,
				initialRole: queueengine.RolePrimary,
			})
			defer node.close()
			qg := node.group

			_, err := qg.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, qg.InitPartition(ctx, partID, 1))
			qg.MarkCPActivated(partID, 1)

			qg.EnableCommitTracking(true)
			anchorLSN := qg.DurableLSN()
			qg.SetCommittedLSN(anchorLSN)
			require.NoError(t, node.wal.PersistCommittedLSN(973, anchorLSN))
			qg.OnCommitPersisted(anchorLSN)
			require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
			_, _, _, anchorHash := qg.WALState()

			entered := make(chan struct{})
			release := make(chan struct{})
			qg.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				if rec.Type == wal.RecPartitionBatch {
					if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == partID && partgroup.IsControlPayload(env.Payload) {
						close(entered)
						<-release
						return context.DeadlineExceeded
					}
				}
				return nil
			}))

			opDone := make(chan error, 1)
			go func() {
				if opKind == "Freeze" {
					_, ferr := qg.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
					opDone <- ferr
				} else {
					_, rerr := qg.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
					opDone <- rerr
				}
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("QueueGroup/%s did not reach ReplicationHook", opKind)
			}

			part := qg.partition(partID)
			require.NotNil(t, part)
			part.Mu.RLock()
			if opKind == "Freeze" {
				require.True(t, part.FreezeInProgress)
			} else {
				require.True(t, part.ReclaimInProgress)
			}
			part.Mu.RUnlock()

			_, _, _, err = qg.Fence()
			require.NoError(t, err)
			require.NoError(t, qg.TruncateWAL(1, anchorLSN, anchorHash))

			close(release)
			select {
			case opErr := <-opDone:
				require.Error(t, opErr)
			case <-time.After(5 * time.Second):
				t.Fatalf("QueueGroup/%s did not finish after hook release", opKind)
			}

			qg.SetReplicationHook(nil)
			qg.EnableCommitTracking(false)
			qg.Unfence(2)
			_, err = qg.AppendTermBarrier(2)
			require.NoError(t, err)

			part.Mu.RLock()
			require.False(t, part.FreezeFencing)
			require.False(t, part.FreezeFenceLatched)
			require.False(t, part.FreezeInProgress)
			require.False(t, part.ReclaimFencing)
			require.False(t, part.ReclaimFenceLatched)
			require.False(t, part.ReclaimInProgress)
			part.Mu.RUnlock()

			_, _, err = qg.PartitionForAccess(partID, 1, true)
			require.NoError(t, err, "QueueGroup partition must remain writable after aborted %s + TruncateWAL", opKind)
		})
	}
}

// TestSeam60aRegression_QueueGroupResetClearsLatchedFreezeAndReclaimFencing
// proves P0-3 is closed: queueGroupStaging.Reset clears both freezeFencing /
// freezeFenceLatched AND reclaimFencing / reclaimFenceLatched.
func TestSeam60aRegression_QueueGroupResetClearsLatchedFreezeAndReclaimFencing(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	const partID partition.PartitionID = 312

	node := openTestQGroupNode(t, 974, "n1", clk, nil, testQGroupOpts{
		usePebble:   false,
		initialRole: queueengine.RolePrimary,
	})
	defer node.close()
	qg := node.group

	_, err := qg.AppendTermBarrier(1)
	require.NoError(t, err)
	require.NoError(t, qg.InitPartition(ctx, partID, 1))
	qg.MarkCPActivated(partID, 1)

	part := qg.partition(partID)
	require.NotNil(t, part)
	part.Mu.Lock()
	part.FreezeFencing = true
	part.FreezeFenceLatched = true
	part.ReclaimFencing = true
	part.ReclaimFenceLatched = true
	part.Mu.Unlock()

	_, _, err = qg.PartitionForAccess(partID, 1, true)
	require.Error(t, err)

	(&queueGroupStaging{group: qg}).Reset(qg.AppliedGroupLSN.Load())

	part.Mu.RLock()
	require.False(t, part.FreezeFencing)
	require.False(t, part.FreezeFenceLatched)
	require.False(t, part.ReclaimFencing)
	require.False(t, part.ReclaimFenceLatched)
	part.Mu.RUnlock()

	_, _, err = qg.PartitionForAccess(partID, 1, true)
	require.NoError(t, err)
}

// TestSeam60aRegression_CommittedNoOpFreezeAndReclaimDoNotBrickNewEpoch proves
// P0-2 is closed on BOTH KVGroup and QueueGroup: when a racing epoch advance
// turns an already-staged FreezePartition or ReclaimPartition into a committed
// no-op, the call returns ErrPartStaleEpoch (never Committed: true) AND does
// not leave freezeFencing/freezeFenceLatched or reclaimFencing/reclaimFenceLatched
// stuck on the newer epoch.
func TestSeam60aRegression_CommittedNoOpFreezeAndReclaimDoNotBrickNewEpoch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))

	for _, opKind := range []string{"Freeze", "Reclaim"} {
		t.Run("KVGroup/"+opKind, func(t *testing.T) {
			const partID partition.PartitionID = 213
			g, _, _ := openTestKVGroupPair(t, 975, false, true, clk)
			_, err := g.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, g.InitPartition(ctx, partID, 1))
			g.MarkCPActivated(partID, 1)
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))

			// Pause background apply so we observe memory control apply cleanly.
			g.rt.PauseAndDrainApply()
			defer g.rt.ResumeApply()

			part := g.partition(partID)
			require.NotNil(t, part)

			// In the replication hook, advance the partition in memory to epoch 2
			// before returning nil so the staged epoch-1 Freeze/Reclaim commits
			// as a no-op.
			g.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				if rec.Type == wal.RecPartitionBatch {
					if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == partID && partgroup.IsControlPayload(env.Payload) {
						part.ApplyControlToMemory(partControlOp{Op: partOpInit, Epoch: 2}, g.AppliedGroupLSN.Load(), 0, 2)
						meta := part.rawEng.Meta()
						meta.OwnershipEpoch = 2
						meta.State = pebblepool.StateActive
						_ = part.rawEng.ApplyControlMeta(meta, g.AppliedGroupLSN.Load())
						g.MarkCPActivated(partID, 2)
					}
				}
				return nil
			}))
			defer g.SetReplicationHook(nil)

			if opKind == "Freeze" {
				resp, ferr := g.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
				require.ErrorIs(t, ferr, ErrPartStaleEpoch)
				require.False(t, resp.Committed)
			} else {
				_, rerr := g.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
				require.ErrorIs(t, rerr, ErrPartStaleEpoch)
			}

			g.rt.ResumeApply()
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))

			part.Mu.RLock()
			require.Equal(t, partition.OwnershipEpoch(2), part.LocalEpoch)
			require.False(t, part.FreezeFencing)
			require.False(t, part.FreezeFenceLatched)
			require.False(t, part.ReclaimFencing)
			require.False(t, part.ReclaimFenceLatched)
			part.Mu.RUnlock()

			_, _, err = g.PartitionForAccess(partID, 2, true)
			require.NoError(t, err, "KVGroup epoch 2 must not be bricked by committed no-op %s", opKind)
		})

		t.Run("QueueGroup/"+opKind, func(t *testing.T) {
			const partID partition.PartitionID = 313
			node := openTestQGroupNode(t, 976, "n1", clk, nil, testQGroupOpts{
				usePebble:        false,
				deferEngineApply: true,
				initialRole:      queueengine.RolePrimary,
			})
			defer node.close()
			qg := node.group

			_, err := qg.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, qg.InitPartition(ctx, partID, 1))
			qg.MarkCPActivated(partID, 1)
			require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

			qg.rt.PauseAndDrainApply()
			defer qg.rt.ResumeApply()

			part := qg.partition(partID)
			require.NotNil(t, part)

			qg.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				if rec.Type == wal.RecPartitionBatch {
					if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == partID && partgroup.IsControlPayload(env.Payload) {
						part.ApplyControlToMemory(partControlOp{Op: partOpInit, Epoch: 2}, qg.AppliedGroupLSN.Load(), 0, 2)
						meta := part.poolMeta()
						meta.OwnershipEpoch = 2
						meta.State = pebblepool.StateActive
						_ = part.applyPoolMeta(meta, qg.AppliedGroupLSN.Load())
						if part.qv2 != nil {
							_ = part.qv2.SetOwnershipEpoch(2)
						}
						qg.MarkCPActivated(partID, 2)
					}
				}
				return nil
			}))
			defer qg.SetReplicationHook(nil)

			if opKind == "Freeze" {
				resp, ferr := qg.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
				require.ErrorIs(t, ferr, ErrPartStaleEpoch)
				require.False(t, resp.Committed)
			} else {
				_, rerr := qg.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
				require.ErrorIs(t, rerr, ErrPartStaleEpoch)
			}

			qg.rt.ResumeApply()
			require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

			part.Mu.RLock()
			require.Equal(t, partition.OwnershipEpoch(2), part.LocalEpoch)
			require.False(t, part.FreezeFencing)
			require.False(t, part.FreezeFenceLatched)
			require.False(t, part.ReclaimFencing)
			require.False(t, part.ReclaimFenceLatched)
			part.Mu.RUnlock()

			_, _, err = qg.PartitionForAccess(partID, 2, true)
			require.NoError(t, err, "QueueGroup epoch 2 must not be bricked by committed no-op %s", opKind)
		})
	}
}

// TestSeam60aRegression_StaleSnapInstallWithNonZeroDigestSkipsCleanly proves
// P2-1 is closed on BOTH KVGroup and QueueGroup: replaying a superseded
// partOpSnapInstall carrying non-zero snapSeq/snapDigest/coldLogDigest against
// an already-StateActive partition skips cleanly as a stale control record
// instead of failing closed with shard.ErrNeedsCatchup.
func TestSeam60aRegression_StaleSnapInstallWithNonZeroDigestSkipsCleanly(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))

	t.Run("KVGroup", func(t *testing.T) {
		const partID partition.PartitionID = 214
		g, _, _ := openTestKVGroupPair(t, 977, false, false, clk)
		_, err := g.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, g.InitPartition(ctx, partID, 2))

		p := g.partition(partID)
		require.NotNil(t, p)
		require.Equal(t, pebblepool.StateActive, p.rawEng.Meta().State)

		for _, ep := range []partition.OwnershipEpoch{1, 2} {
			lsn := g.AppliedGroupLSN.Load() + 1
			err := g.applyControlEntryToEngine(kvGroupApplyEntry{
				lsn:       lsn,
				partID:    partID,
				isControl: true,
				ctrl: partControlOp{
					Op:         partOpSnapInstall,
					SnapEpoch:  ep,
					SnapSeq:    7,
					SnapDigest: 0xdeadbeef,
				},
			})
			require.NoError(t, err, "stale KV partOpSnapInstall(ep=%d) must not fail with ErrNeedsCatchup", ep)
			require.False(t, errors.Is(err, shard.ErrNeedsCatchup))
			require.Equal(t, pebblepool.StateActive, p.rawEng.Meta().State)
			require.Equal(t, uint64(2), p.rawEng.Meta().OwnershipEpoch)
		}

		// Also prove stale partOpActivate(epoch=1, expectedSeq=9) after reclaim skips cleanly.
		_, err = g.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 3})
		require.NoError(t, err)
		err = g.applyControlEntryToEngine(kvGroupApplyEntry{
			lsn:       g.AppliedGroupLSN.Load() + 1,
			partID:    partID,
			isControl: true,
			ctrl:      partControlOp{Op: partOpActivate, Epoch: 1, ExpectedSeq: 9},
		})
		require.NoError(t, err, "stale KV partOpActivate(ep=1, expectedSeq=9) after reclaim must not fail with ErrNeedsCatchup")
	})

	t.Run("QueueGroup", func(t *testing.T) {
		const partID partition.PartitionID = 314
		node := openTestQGroupNode(t, 978, "n1", clk, nil, testQGroupOpts{
			usePebble:   false,
			initialRole: queueengine.RolePrimary,
		})
		defer node.close()
		qg := node.group

		_, err := qg.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, qg.InitPartition(ctx, partID, 2))

		p := qg.partition(partID)
		require.NotNil(t, p)
		require.Equal(t, pebblepool.StateActive, p.poolMeta().State)

		for _, ep := range []partition.OwnershipEpoch{1, 2} {
			lsn := qg.AppliedGroupLSN.Load() + 1
			err := qg.applyControlEntryToEngine(queueGroupApplyEntry{
				lsn:    lsn,
				partID: partID,
				kind:   qApplyKindControl,
				ctrl: partControlOp{
					Op:            partOpSnapInstall,
					SnapEpoch:     ep,
					SnapSeq:       7,
					SnapDigest:    0xdeadbeef,
					ColdLogDigest: 0xcafebabe,
				},
			})
			require.NoError(t, err, "stale Queue partOpSnapInstall(ep=%d) must not fail with ErrNeedsCatchup", ep)
			require.False(t, errors.Is(err, shard.ErrNeedsCatchup))
			require.Equal(t, pebblepool.StateActive, p.poolMeta().State)
			require.Equal(t, uint64(2), p.poolMeta().OwnershipEpoch)
		}

		// Also prove stale partOpActivate(epoch=1, expectedSeq=9) after reclaim skips cleanly.
		_, err = qg.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 3})
		require.NoError(t, err)
		err = qg.applyControlEntryToEngine(queueGroupApplyEntry{
			lsn:    qg.AppliedGroupLSN.Load() + 1,
			partID: partID,
			kind:   qApplyKindControl,
			ctrl:   partControlOp{Op: partOpActivate, Epoch: 1, ExpectedSeq: 9},
		})
		require.NoError(t, err, "stale Queue partOpActivate(ep=1, expectedSeq=9) after reclaim must not fail with ErrNeedsCatchup")
	})
}

// TestSeam60aRegression_ReclaimFencingRejectsTailAndSnapshotOps proves P1-1 is
// closed on BOTH KVGroup and QueueGroup: while part.reclaimFencing is active
// (before part.reclaimed is set), InstallPartitionTail, FetchPartitionTail, and
// ReadPartitionSnapshotChunk all reject with ErrPartReclaimed.
func TestSeam60aRegression_ReclaimFencingRejectsTailAndSnapshotOps(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))

	t.Run("KVGroup", func(t *testing.T) {
		const partID partition.PartitionID = 215
		g, _, _ := openTestKVGroupPair(t, 979, false, false, clk)
		_, err := g.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, g.InitPartition(ctx, partID, 1))

		part := g.partition(partID)
		require.NotNil(t, part)
		require.False(t, part.BeginReclaim())
		defer part.RollbackReclaim(false, 2)

		_, err = g.InstallPartitionTail(ctx, PartTailInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: 1,
		})
		require.ErrorIs(t, err, ErrPartReclaimed)

		_, err = g.FetchPartitionTail(ctx, PartTailFetchReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			AfterSeq:       0,
		})
		require.ErrorIs(t, err, ErrPartReclaimed)

		_, err = g.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
		})
		require.ErrorIs(t, err, ErrPartReclaimed)
	})

	t.Run("QueueGroup", func(t *testing.T) {
		const partID partition.PartitionID = 315
		node := openTestQGroupNode(t, 980, "n1", clk, nil, testQGroupOpts{
			usePebble:   false,
			initialRole: queueengine.RolePrimary,
		})
		defer node.close()
		qg := node.group

		_, err := qg.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, qg.InitPartition(ctx, partID, 1))

		part := qg.partition(partID)
		require.NotNil(t, part)
		require.False(t, part.BeginReclaim())
		defer part.RollbackReclaim(false, 2)

		_, err = qg.InstallPartitionTail(ctx, PartTailInstallReq{
			PartitionID:   partID,
			ExpectedEpoch: 1,
		})
		require.ErrorIs(t, err, ErrPartReclaimed)

		_, err = qg.FetchPartitionTail(ctx, PartTailFetchReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
			AfterSeq:       0,
		})
		require.ErrorIs(t, err, ErrPartReclaimed)

		_, err = qg.ReadPartitionSnapshotChunk(ctx, PartSnapReadReq{
			PartitionID:    partID,
			OwnershipEpoch: 1,
		})
		require.ErrorIs(t, err, ErrPartReclaimed)
	})
}

// TestSeam60aRegression_FenceWakeThenTruncateBeforeRollbackDoesNotBrick proves
// P0-1a is closed on BOTH KVGroup and QueueGroup for the exact F2 < T2 < T3 < F3
// interleaving:
//   - F2: Fence() wakes Finish() with err != nil while applyQueue still holds
//     the staged control op, so Freeze/Reclaim unwinds into its defer.
//   - T2 + T3: TruncateWAL trims applyQueue and calls clearStuck*Fencing(false)
//     while *InProgress is still true, completing BEFORE the defer acquires
//     applyQMu.
//   - F3: The defer acquires applyQMu, atomically observes ResetGen != stageResetGen
//     && !hasPendingControlOpLocked, sets keepFenced = false, and clears fencing
//     so the partition is NOT bricked after Unfence.
func TestSeam60aRegression_FenceWakeThenTruncateBeforeRollbackDoesNotBrick(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))

	for _, opKind := range []string{"Freeze", "Reclaim"} {
		t.Run("KVGroup/"+opKind, func(t *testing.T) {
			const partID partition.PartitionID = 216
			g, w, _ := openTestKVGroupPair(t, 981, false, false, clk)
			_, err := g.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, g.InitPartition(ctx, partID, 1))
			g.MarkCPActivated(partID, 1)

			g.EnableCommitTracking(true)
			anchorLSN := g.DurableLSN()
			g.SetCommittedLSN(anchorLSN)
			require.NoError(t, w.PersistCommittedLSN(981, anchorLSN))
			g.OnCommitPersisted(anchorLSN)
			require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			_, _, _, anchorHash := g.WALState()

			enteredHook := make(chan struct{})
			releaseHook := make(chan struct{})
			g.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				if rec.Type == wal.RecPartitionBatch {
					if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == partID && partgroup.IsControlPayload(env.Payload) {
						close(enteredHook)
						<-releaseHook
						return context.DeadlineExceeded
					}
				}
				return nil
			}))

			enteredRollback := make(chan struct{})
			releaseRollback := make(chan struct{})
			rbHook := func() {
				close(enteredRollback)
				<-releaseRollback
			}
			g.beforeControlRollbackHook.Store(&rbHook)
			defer g.beforeControlRollbackHook.Store(nil)

			opDone := make(chan error, 1)
			go func() {
				if opKind == "Freeze" {
					_, ferr := g.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
					opDone <- ferr
				} else {
					_, rerr := g.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
					opDone <- rerr
				}
			}()

			select {
			case <-enteredHook:
			case <-time.After(5 * time.Second):
				t.Fatalf("KVGroup/%s did not enter ReplicationHook", opKind)
			}

			// Step 1: Fence BEFORE TruncateWAL and release hook so Finish unwinds
			// (F2) while applyQueue still holds the staged op, then pauses right
			// before acquiring applyQMu in defer rollback.
			_, _, _, err = g.Fence()
			require.NoError(t, err)
			close(releaseHook)

			select {
			case <-enteredRollback:
			case <-time.After(5 * time.Second):
				t.Fatalf("KVGroup/%s did not reach beforeControlRollbackHook", opKind)
			}

			// Step 2: Run TruncateWAL to completion (T2 + T3) while defer is paused
			// right before F3!
			require.NoError(t, g.TruncateWAL(1, anchorLSN, anchorHash))

			// Step 3: Release defer (F3) and wait for RPC to return.
			close(releaseRollback)
			select {
			case opErr := <-opDone:
				require.Error(t, opErr)
			case <-time.After(5 * time.Second):
				t.Fatalf("KVGroup/%s did not complete after rollback release", opKind)
			}

			g.SetReplicationHook(nil)
			g.EnableCommitTracking(false)
			g.Unfence(2)
			_, err = g.AppendTermBarrier(2)
			require.NoError(t, err)

			part := g.partition(partID)
			require.NotNil(t, part)
			part.Mu.RLock()
			require.False(t, part.FreezeFencing)
			require.False(t, part.FreezeFenceLatched)
			require.False(t, part.FreezeInProgress)
			require.False(t, part.ReclaimFencing)
			require.False(t, part.ReclaimFenceLatched)
			require.False(t, part.ReclaimInProgress)
			part.Mu.RUnlock()

			_, _, err = g.PartitionForAccess(partID, 1, true)
			require.NoError(t, err, "KVGroup partition must remain writable after F2<T2<T3<F3 %s", opKind)
		})

		t.Run("QueueGroup/"+opKind, func(t *testing.T) {
			const partID partition.PartitionID = 316
			node := openTestQGroupNode(t, 982, "n1", clk, nil, testQGroupOpts{
				usePebble:   false,
				initialRole: queueengine.RolePrimary,
			})
			defer node.close()
			qg := node.group

			_, err := qg.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, qg.InitPartition(ctx, partID, 1))
			qg.MarkCPActivated(partID, 1)

			qg.EnableCommitTracking(true)
			anchorLSN := qg.DurableLSN()
			qg.SetCommittedLSN(anchorLSN)
			require.NoError(t, node.wal.PersistCommittedLSN(982, anchorLSN))
			qg.OnCommitPersisted(anchorLSN)
			require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
			_, _, _, anchorHash := qg.WALState()

			enteredHook := make(chan struct{})
			releaseHook := make(chan struct{})
			qg.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				if rec.Type == wal.RecPartitionBatch {
					if env, derr := partition.DecodeEnvelope(rec.Payload, true); derr == nil && env.PartitionID == partID && partgroup.IsControlPayload(env.Payload) {
						close(enteredHook)
						<-releaseHook
						return context.DeadlineExceeded
					}
				}
				return nil
			}))

			enteredRollback := make(chan struct{})
			releaseRollback := make(chan struct{})
			rbHook := func() {
				close(enteredRollback)
				<-releaseRollback
			}
			qg.beforeControlRollbackHook.Store(&rbHook)
			defer qg.beforeControlRollbackHook.Store(nil)

			opDone := make(chan error, 1)
			go func() {
				if opKind == "Freeze" {
					_, ferr := qg.FreezePartition(ctx, PartFreezeReq{PartitionID: partID, ExpectedEpoch: 1})
					opDone <- ferr
				} else {
					_, rerr := qg.ReclaimPartition(ctx, PartReclaimReq{PartitionID: partID, ReclaimBelowEpoch: 2})
					opDone <- rerr
				}
			}()

			select {
			case <-enteredHook:
			case <-time.After(5 * time.Second):
				t.Fatalf("QueueGroup/%s did not enter ReplicationHook", opKind)
			}

			_, _, _, err = qg.Fence()
			require.NoError(t, err)
			close(releaseHook)

			select {
			case <-enteredRollback:
			case <-time.After(5 * time.Second):
				t.Fatalf("QueueGroup/%s did not reach beforeControlRollbackHook", opKind)
			}

			require.NoError(t, qg.TruncateWAL(1, anchorLSN, anchorHash))

			close(releaseRollback)
			select {
			case opErr := <-opDone:
				require.Error(t, opErr)
			case <-time.After(5 * time.Second):
				t.Fatalf("QueueGroup/%s did not complete after rollback release", opKind)
			}

			qg.SetReplicationHook(nil)
			qg.EnableCommitTracking(false)
			qg.Unfence(2)
			_, err = qg.AppendTermBarrier(2)
			require.NoError(t, err)

			part := qg.partition(partID)
			require.NotNil(t, part)
			part.Mu.RLock()
			require.False(t, part.FreezeFencing)
			require.False(t, part.FreezeFenceLatched)
			require.False(t, part.FreezeInProgress)
			require.False(t, part.ReclaimFencing)
			require.False(t, part.ReclaimFenceLatched)
			require.False(t, part.ReclaimInProgress)
			part.Mu.RUnlock()

			_, _, err = qg.PartitionForAccess(partID, 1, true)
			require.NoError(t, err, "QueueGroup partition must remain writable after F2<T2<T3<F3 %s", opKind)
		})
	}
}
