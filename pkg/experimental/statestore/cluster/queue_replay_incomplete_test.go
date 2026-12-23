package cluster

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestQueueGroupSingleCutCrashRecoveryAndEarlyCheckpoint verifies that:
//  1. Post-checkpoint cold deletes/rewrites/cancels never mutate pre-checkpoint
//     Pebble keys before the next Checkpoint, so crashing after Pebble flushes
//     ahead of checkpoint.bin recovers cleanly with zero ErrReplayIncomplete.
//  2. Sustained cold drains that grow PendingCutSize() past the group threshold
//     trigger HasMaintenanceWork() and an early Checkpoint inside RunColdGC,
//     returning PendingCutSize() to 0 and advancing 0x7C|0x08 AppliedCutSeq.
func TestQueueGroupSingleCutCrashRecoveryAndEarlyCheckpoint(t *testing.T) {
	const (
		partID partition.PartitionID    = 7
		epoch  partition.OwnershipEpoch = 1
	)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	backing := newTestQGroupBacking(9400)
	opts := testQGroupOpts{
		usePebble:        true,
		directColdLeadMS: 5_000,
	}
	node := openTestQGroupNode(t, 940, "n1", clk, backing, opts)
	defer func() { node.close() }()
	require.NoError(t, node.group.InitPartition(ctx, partID, epoch))
	node.group.MarkCPActivated(partID, epoch)

	ptr := makeTestPtr(7, 1)
	add := func(id string, leadMS int64) {
		_, err := node.group.Enqueue(ctx, partID, epoch, makeTestEnqueueReq(ptr, id, clk.NowMS()+leadMS, []byte("payload-"+id)))
		require.NoError(t, err)
		require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	}

	// Enqueue 12 far-future cold items and checkpoint them durably.
	const nItems = 12
	for i := 0; i < nItems; i++ {
		add(fmt.Sprintf("cold-%02d", i), 60_000+int64(i*10))
	}
	require.NoError(t, node.group.ReclaimWALContext(ctx))
	p := node.group.partition(partID)
	require.Equal(t, uint64(p.qv2.CheckpointSeq()), p.coldStore.AppliedCutSeq())
	require.Equal(t, 0, p.qv2.PendingCutSize())

	// Claim and ack half of the pre-checkpoint cold items, flush Pebble WITHOUT
	// checkpointing, and verify PendingCutSize grows while pre-cut rows stay intact.
	clk.Advance(2 * time.Minute)
	cl, err := p.qv2.ClaimBatch(ctx, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   6,
		LeaseTTLMS: 30_000,
		ClientID:   "c1",
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 6)
	for _, it := range cl.Items {
		require.NoError(t, p.qv2.AckLease(ctx, queueengine.AckLeaseReq{
			ItemKey:  it.ItemKey,
			Token:    it.Token,
			ClientID: "c1",
		}))
	}
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	require.GreaterOrEqual(t, p.qv2.PendingCutSize(), 6)

	// Flush Pebble ahead of checkpoint.bin, then crash and reopen.
	_, err = node.group.flushDBContext(ctx)
	require.NoError(t, err)
	node.close()

	node = openTestQGroupNode(t, 940, "n1", clk, backing, opts)
	node.group.MarkCPActivated(partID, epoch)
	p = node.group.partition(partID)

	// Under Single-Cut, Checkpoint and ReclaimWAL succeed immediately after recovery
	// (never blocked by ErrReplayIncomplete).
	rt := node.group.Runtime()
	require.NoError(t, node.group.ReclaimWALContext(ctx))
	require.NoError(t, rt.UnhealthyError())
	require.Equal(t, node.group.appliedGroupLSN.Load(), rt.CheckpointLSN())
	require.Equal(t, 0, p.qv2.PendingCutSize())
	require.Equal(t, uint64(p.qv2.CheckpointSeq()), p.coldStore.AppliedCutSeq())

	// Verify only the 6 un-acked cold items remain live.
	for i := 0; i < 6; i++ {
		_, gerr := p.qv2.GetItem(ctx, stqueue.HashItemID([]byte(fmt.Sprintf("cold-%02d", i))))
		require.ErrorIs(t, gerr, stqueue.ErrNotFound)
	}
	for i := 6; i < nItems; i++ {
		_, gerr := p.qv2.GetItem(ctx, stqueue.HashItemID([]byte(fmt.Sprintf("cold-%02d", i))))
		require.NoError(t, gerr)
	}

	// Verify PendingCutSize threshold triggers HasMaintenanceWork and early Checkpoint in RunColdGC.
	node.group.pendingCutCheckpointThreshold = 4
	cl2, err := p.qv2.ClaimBatch(ctx, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   6,
		LeaseTTLMS: 30_000,
		ClientID:   "c1",
	})
	require.NoError(t, err)
	require.Len(t, cl2.Items, 6)
	for _, it := range cl2.Items {
		require.NoError(t, p.qv2.AckLease(ctx, queueengine.AckLeaseReq{
			ItemKey:  it.ItemKey,
			Token:    it.Token,
			ClientID: "c1",
		}))
	}
	require.NoError(t, node.group.FlushPendingReplicatedContext(ctx))
	require.GreaterOrEqual(t, p.qv2.PendingCutSize(), 4)
	require.True(t, node.group.HasMaintenanceWork(), "PendingCutSize >= threshold must signal maintenance work")

	_, err = node.group.RunColdGC(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, 0, p.qv2.PendingCutSize(), "RunColdGC must trigger early checkpoint to drain pendingCut")
	require.Equal(t, uint64(p.qv2.CheckpointSeq()), p.coldStore.AppliedCutSeq())
}

// TestQueueGroupSingleCutRF3FollowerEarlyCheckpointAndMidCutCrashParity verifies
// Single-Cut across a 3-node RF3 QueueGroup (real Pebble + coldlog + DeferEngineApply):
//  1. Sustained cold drains grow PendingCutSize past threshold on BOTH primary and
//     followers, causing the Follower's production RunColdGC() to trigger an early
//     Checkpoint().
//  2. Injecting a mid-cut (FileWritten, post-rename / pre-CommitCheckpointCut) crash
//     on the Follower followed by abrupt crash+reopen cleanly recovers the Follower's
//     embedded pendingCut without corruption or resurrection.
//  3. After a subsequent Follower early Checkpoint via RunColdGC() and leadership
//     failover to that recovered Follower, all 3 replicas maintain exact logical state
//     parity and drain cleanly to baseline.
func TestQueueGroupSingleCutRF3FollowerEarlyCheckpointAndMidCutCrashParity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	cc := newQV2CrashCluster(t, clk, func(_ string, cfg *NodeConfig) {
		cfg.QueueDirectColdLeadMS = 60_000
		cfg.QueueColdLogSegmentBytes = 32 << 10
		cfg.QueueColdLogSealIdleAge = 10 * time.Millisecond
		cfg.QueueMaintInterval = time.Hour
	})

	tbl := cc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	parts := tbl.PartitionsForGroup(sid)
	require.Len(t, parts, 1)
	partID := parts[0].PartitionID

	groupScope := findQueueGroupForShard(t, tbl, sid, 0x51C7)
	ptrWave1 := makeQueuePointerForGroup(groupScope, 1, 101)
	ptrWave2 := makeQueuePointerForGroup(groupScope, 2, 202)
	ptrKeep := makeQueuePointerForGroup(groupScope, 3, 303)
	allPtrs := []stqueue.PointerKey{ptrWave1, ptrWave2, ptrKeep}

	nowMS := clk.NowMS()
	liveGrp := qv2MakeULIDGroup(nowMS-60_000, 1)

	expectedLive := make(map[stqueue.ItemKey][]byte)

	// Seed 20 cold items on ptrWave1 (+90s), 20 cold items on ptrWave2 (+220s),
	// and 6 cold items on ptrKeep (+350s).
	for i := range 20 {
		payload := qv2MakeRealisticPayload('A', uint64(i+1), 1)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrWave1,
			ItemID:  fmt.Appendf(nil, "rf3-w1-%02d", i),
			GroupID: liveGrp,
			AtMS:    nowMS + 90_000 + int64(i),
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = payload
	}
	for i := range 20 {
		payload := qv2MakeRealisticPayload('B', uint64(100+i), 1)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrWave2,
			ItemID:  fmt.Appendf(nil, "rf3-w2-%02d", i),
			GroupID: liveGrp,
			AtMS:    nowMS + 220_000 + int64(i),
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = payload
	}
	for i := range 6 {
		payload := qv2MakeRealisticPayload('K', uint64(200+i), 1)
		enq, err := cc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrKeep,
			ItemID:  fmt.Appendf(nil, "rf3-keep-%02d", i),
			GroupID: liveGrp,
			AtMS:    nowMS + 350_000 + int64(i),
			Payload: payload,
		})
		require.NoError(t, err)
		expectedLive[enq.ItemIDHash] = payload
	}

	priID := cc.coord.Table().Shards[sid].Primary
	var folID string
	for _, nid := range cc.nodeOrder {
		if nid != priID {
			folID = nid
			break
		}
	}
	require.NotEmpty(t, folID)

	// Wait for all 3 replicas to apply and take baseline Checkpoint on all 3 nodes.
	baseLSN := cc.nodes[priID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, baseLSN)
	for _, nid := range cc.nodeOrder {
		_, err := cc.nodes[nid].QueueGroup(sid).Checkpoint(ctx)
		require.NoError(t, err)
	}

	// Phase 1: Drain 18 of 20 items from ptrWave1 and requeue the other 2 to +320s
	// with replaced payloads so the Follower builds >= 16 deferred Single-Cut ops.
	clk.AdvanceWall(100 * time.Second)
	cb1, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrWave1,
		MaxItems:    20,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "rf3-w1",
	})
	require.NoError(t, err)
	require.Len(t, cb1.Items, 20)
	for idx, it := range cb1.Items {
		_, err := cc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   30_000,
			ClientID:     "rf3-w1",
		})
		require.NoError(t, err)
		if idx < 18 {
			require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash:   it.ItemIDHash,
				LeaseToken:   it.LeaseToken,
				LogicalToken: it.LogicalToken,
				ClientID:     "rf3-w1",
			}))
			delete(expectedLive, it.ItemIDHash)
		} else {
			newPayload := qv2MakeRealisticPayload('R', uint64(300+idx), 2)
			require.NoError(t, cc.client.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash:     it.ItemIDHash,
				LeaseToken:     it.LeaseToken,
				LogicalToken:   it.LogicalToken,
				NewAtMS:        nowMS + 320_000 + int64(idx),
				Payload:        newPayload,
				ReplacePayload: true,
				ClientID:       "rf3-w1",
			}))
			expectedLive[it.ItemIDHash] = newPayload
		}
	}
	w1LSN := cc.nodes[priID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, w1LSN)

	// Arm low PendingCut threshold on the Follower AND inject a mid-cut crash
	// strictly after checkpoint.bin rename and before CommitCheckpointCut!
	folQG := cc.nodes[folID].QueueGroup(sid)
	folQG.pendingCutCheckpointThreshold = 16
	folPart := folQG.partition(partID)
	require.NotNil(t, folPart)
	require.GreaterOrEqual(t, folPart.qv2.PendingCutSize(), 16)
	require.True(t, folQG.HasMaintenanceWork(), "follower must report maintenance work when PendingCutSize >= threshold")

	midCutErr := errors.New("injected follower mid-cut FileWritten crash")
	hookFired := false
	folPart.qv2.SetBeforeCommitCutHookForTest(func() error {
		hookFired = true
		return midCutErr
	})
	_, gcErr := folQG.RunColdGC(ctx, 0)
	require.True(t, hookFired, "follower RunColdGC must trigger early Checkpoint and hit beforeCommitCutHook")
	require.ErrorIs(t, gcErr, midCutErr)
	require.True(t, folPart.coldStore.HasInFlightCut(), "follower must keep inFlightCut pinned after mid-cut failure")

	// Abruptly crash & reopen the Follower (zero pre-crash flush).
	cc.crashNode(folID)
	cc.reopenNode(folID)
	cc.waitAllOpenAndSynced(12 * time.Second)
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, w1LSN)

	folQG = cc.nodes[folID].QueueGroup(sid)
	folPart = folQG.partition(partID)
	require.NotNil(t, folPart)
	require.Equal(t, 0, folPart.qv2.PendingCutSize(), "recovered follower must have committed mid-cut pendingCut")
	require.False(t, folPart.coldStore.HasInFlightCut())
	require.Equal(t, uint64(folPart.qv2.CheckpointSeq()), folPart.coldStore.AppliedCutSeq())
	qv2AssertRF3LogicalParity(t, ctx, "after-follower-midcut-crash", cc.nodes, cc.nodeOrder, sid, partID, priID, allPtrs, nil, true)

	// Phase 2: Drain 18 of 20 pre-cut items from ptrWave2 and verify Follower's
	// production RunColdGC() triggers early Checkpoint() cleanly WITHOUT crash!
	clk.AdvanceWall(130 * time.Second)
	cb2, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrWave2,
		MaxItems:    18,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "rf3-w2",
	})
	require.NoError(t, err)
	require.Len(t, cb2.Items, 18)
	for _, it := range cb2.Items {
		_, err := cc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   30_000,
			ClientID:     "rf3-w2",
		})
		require.NoError(t, err)
		require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			ClientID:     "rf3-w2",
		}))
		delete(expectedLive, it.ItemIDHash)
	}
	w2LSN := cc.nodes[priID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, w2LSN)

	folQG.pendingCutCheckpointThreshold = 16
	require.GreaterOrEqual(t, folPart.qv2.PendingCutSize(), 16)
	require.True(t, folQG.HasMaintenanceWork())
	_, err = folQG.RunColdGC(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, 0, folPart.qv2.PendingCutSize(), "follower RunColdGC must drain PendingCutSize to 0 via early Checkpoint")
	require.Equal(t, uint64(folPart.qv2.CheckpointSeq()), folPart.coldStore.AppliedCutSeq())

	// Phase 3: Fail over leadership to the recovered Follower and assert exact
	// logical parity + exact byte-for-byte drain of all remaining live items.
	srBefore := cc.coord.Table().Shards[sid]
	_, err = cc.coord.Propose(ctx, Command{
		Type:          CmdElectPrimary,
		ShardID:       sid,
		ExpectedEpoch: srBefore.Epoch,
		ExpectedTerm:  srBefore.Term,
		NodeID:        folID,
		Force:         true,
	})
	require.NoError(t, err)
	queueTCPWaitUntil(t, 10*time.Second, "recovered follower elected primary", func() bool {
		sr := cc.coord.Table().Shards[sid]
		if sr.Primary != folID || sr.MinCommittedTerm < sr.Term {
			return false
		}
		rep := cc.nodes[folID].Replica(sid)
		return rep != nil && rep.IsOpen() && rep.Mode() == ModePrimary
	})
	cc.waitAllOpenAndSynced(12 * time.Second)
	failoverLSN := cc.nodes[folID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, failoverLSN)
	qv2AssertRF3LogicalParity(t, ctx, "after-failover-to-follower", cc.nodes, cc.nodeOrder, sid, partID, folID, allPtrs, nil, true)

	// Advance clock past all remaining due times and drain everything via the new primary.
	clk.AdvanceWall(200 * time.Second)
	gotLive := make(map[stqueue.ItemKey][]byte)
	for _, ptr := range allPtrs {
		for {
			cb, err := cc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    16,
				LeaseTTLMS:  30_000,
				Provisional: true,
				ClientID:    "rf3-drain",
			})
			require.NoError(t, err)
			if len(cb.Items) == 0 {
				break
			}
			for _, it := range cb.Items {
				_, err := cc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					LeaseTTLMS:   30_000,
					ClientID:     "rf3-drain",
				})
				require.NoError(t, err)
				require.NoError(t, cc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					ClientID:     "rf3-drain",
				}))
				_, dup := gotLive[it.ItemIDHash]
				require.False(t, dup, "duplicate delivery of %x", it.ItemIDHash[:4])
				gotLive[it.ItemIDHash] = append([]byte(nil), it.Payload...)
			}
		}
	}
	require.Equal(t, expectedLive, gotLive, "drained payloads after follower mid-cut crash & failover must match oracle")

	// Final Checkpoint + RunColdGC across all 3 nodes must return to clean baseline.
	drainLSN := cc.nodes[folID].QueueGroup(sid).CommittedLSN()
	qv2WaitAllReplicasApplied(t, cc.nodes, cc.nodeOrder, sid, drainLSN)
	for _, nid := range cc.nodeOrder {
		qg := cc.nodes[nid].QueueGroup(sid)
		_, err := qg.Checkpoint(ctx)
		require.NoError(t, err)
		_, err = qg.RunColdGC(ctx, 0)
		require.NoError(t, err)
		p := qg.partition(partID)
		require.Equal(t, 0, p.qv2.PendingCutSize())
		st := p.qv2.Stats()
		require.Zero(t, st.HotItems+st.ColdItems+st.InProgItems)
	}
}
