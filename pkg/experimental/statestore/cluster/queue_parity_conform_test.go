package cluster

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// qv2ParityTimeoutHook wraps a QueueGroup's ReplicationHook to delay the next
// armed mutation by delay before forwarding to the real replicator hook. This
// lets a short-timeout client call time out while the WAL record actually
// commits on the RF3 quorum, exercising real commit-timeout duplicate retries.
type qv2ParityTimeoutHook struct {
	next   engine.ReplicationHook
	armed  atomic.Bool
	delay  time.Duration
	fired  atomic.Int64
	doneCh chan struct{}
	mu     sync.Mutex
}

func (h *qv2ParityTimeoutHook) Arm(delay time.Duration) chan struct{} {
	h.mu.Lock()
	h.delay = delay
	ch := make(chan struct{})
	h.doneCh = ch
	h.mu.Unlock()
	h.armed.Store(true)
	return ch
}

func (h *qv2ParityTimeoutHook) OnMutation(ctx context.Context, rec wal.Record) error {
	if h.armed.CompareAndSwap(true, false) {
		h.mu.Lock()
		d := h.delay
		ch := h.doneCh
		h.mu.Unlock()
		time.Sleep(d)
		err := h.next.OnMutation(context.Background(), rec)
		h.fired.Add(1)
		if ch != nil {
			close(ch)
		}
		return err
	}
	return h.next.OnMutation(ctx, rec)
}

// TestQueueV2ClusterRF3ParityWithFailoverAndCommitTimeouts runs deterministic
// randomized Queue v2 workloads over a real 3-node RF3 TCP cluster
// (DeferEngineApply=true, real Pebble + coldlog) combining hot and direct-to-cold
// enqueues (1.5 KiB payloads), commit-timeout duplicate retries, batch confirms
// and acks, hot/cold requeues, item/group/bulk cancels, and multiple primary
// step-downs / leader failovers. After draining deferred applies across all 3
// replicas, it asserts exact logical state equivalence across Primary and both
// Followers, zero FollowerColdPayloadReads and zero FollowerExactIndexProbes on
// every follower throughout the entire run, and 100% survival of every
// acknowledged op across every primary step-down.
func TestQueueClusterRF3ParityWithFailoverAndCommitTimeouts(t *testing.T) {
	const seed uint64 = 0x5EED_B3_2026
	rng := rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15))
	t.Logf("running RF3 parity differential suite with seed=0x%x", seed)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueDirectColdLeadMS = 60_000
			cfg.QueueColdLogSegmentBytes = 32 << 10
			cfg.QueueColdLogSealIdleAge = 20 * time.Millisecond
			cfg.QueueLeaderInterval = 30 * time.Millisecond
			cfg.QueueMaintInterval = time.Hour
			cfg.KVCommitPersistInterval = 20 * time.Millisecond
		},
	})

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	partID := tbl.PartitionsForGroup(sid)[0].PartitionID

	for _, nid := range tc.nodeOrder {
		qg := tc.nodes[nid].QueueGroup(sid)
		require.NotNil(t, qg)
		require.True(t, qg.deferEngineApply, "node %s must run with DeferEngineApply=true", nid)
	}

	groupScope := findQueueGroupForShard(t, tbl, sid, 0x7A41)
	const numPtrs = 6
	ptrs := make([]stqueue.PointerKey, numPtrs)
	allSeenPtrs := make([]stqueue.PointerKey, 0, numPtrs+8)
	for i := range numPtrs {
		ptrs[i] = makeQueuePointerForGroup(groupScope, uint64(i+1), uint64(100+i))
		allSeenPtrs = append(allSeenPtrs, ptrs[i])
	}
	nextPtrIdx := uint64(numPtrs)
	const numGroups = 5
	baseGroupTS := clk.NowMS()
	groups := make([][16]byte, numGroups)
	for i := range numGroups {
		groups[i] = qv2MakeULIDGroup(baseGroupTS+int64(i)*10_000, uint64(i+1))
	}

	type trackedItem struct {
		key      stqueue.ItemKey
		itemID   []byte
		ptr      stqueue.PointerKey
		groupID  [16]byte
		atMS     int64
		payload  []byte
		inProg   bool
		leaseTok uint64
		logTok   stqueue.LogicalLeaseToken
		clientID string
	}
	liveItems := make(map[stqueue.ItemKey]*trackedItem)
	var (
		nextItemID     uint64
		nextGroupID    uint64 = numGroups
		payloadVer     uint32
		timeoutCount   int
		failoverCount  int
		hasLazyCancels bool
	)

	assertAllFollowersZeroColdReads := func(stage string) {
		t.Helper()
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(sid)
			require.NotNil(t, qg, "%s: node %s QueueGroup missing", stage, nid)
			require.Zero(t, qg.FollowerColdPayloadReads(),
				"%s (seed=0x%x): node %s FollowerColdPayloadReads must remain 0", stage, seed, nid)
			require.Zero(t, qg.FollowerExactIndexProbes(),
				"%s (seed=0x%x): node %s FollowerExactIndexProbes must remain 0", stage, seed, nid)
		}
	}

	assertFullRF3Parity := func(stage string) {
		t.Helper()
		assertAllFollowersZeroColdReads(stage)
		curPri := tc.coord.Table().Shards[sid].Primary
		commitLSN := tc.nodes[curPri].QueueGroup(sid).CommittedLSN()
		qv2WaitAllReplicasApplied(t, tc.nodes, tc.nodeOrder, sid, commitLSN)

		var inProgKeys []stqueue.ItemKey
		for k, it := range liveItems {
			if it.inProg {
				inProgKeys = append(inProgKeys, k)
			}
		}
		qv2AssertRF3LogicalParity(t, ctx, stage, tc.nodes, tc.nodeOrder, sid, partID, curPri, allSeenPtrs, inProgKeys, hasLazyCancels)
		assertAllFollowersZeroColdReads(stage + "/post-inspect")
	}

	// Verify every acknowledged item currently in liveItems survives on the active primary.
	assertAckedOpsSurviveOnPrimary := func(stage string) {
		t.Helper()
		for k, want := range liveItems {
			got, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
				ItemIDHash: k,
				GroupScope: groupScope,
			})
			require.NoError(t, err, "%s (seed=0x%x): acknowledged item %x lost after failover", stage, seed, k)
			require.Equal(t, want.ptr, got.Pointer, "%s: item %x pointer mismatch", stage, k)
			require.Equal(t, want.atMS, got.AtMS, "%s: item %x AtMS mismatch", stage, k)
			require.Equal(t, want.payload, got.Payload, "%s: item %x 1.5 KiB payload mismatch", stage, k)
			require.Equal(t, want.inProg, got.InProgress, "%s: item %x inProg mismatch", stage, k)
		}
	}

	stepDownAndElectNext := func(stage string) {
		t.Helper()
		curTbl := tc.coord.Table()
		sr := curTbl.Shards[sid]
		oldPri := sr.Primary
		var nextPri string
		for i, nid := range tc.nodeOrder {
			if nid == oldPri {
				nextPri = tc.nodeOrder[(i+1)%len(tc.nodeOrder)]
				break
			}
		}
		require.NotEmpty(t, nextPri)

		// Wait until replicas have replicated committed state before graceful step-down
		// so all acknowledged writes are guaranteed quorum-durable.
		oldCommitted := tc.nodes[oldPri].QueueGroup(sid).CommittedLSN()
		qv2WaitAllReplicasApplied(t, tc.nodes, tc.nodeOrder, sid, oldCommitted)

		_, err := tc.coord.Propose(ctx, Command{
			Type:          CmdElectPrimary,
			ShardID:       sid,
			ExpectedEpoch: sr.Epoch,
			ExpectedTerm:  sr.Term,
			NodeID:        nextPri,
			Force:         true,
		})
		require.NoError(t, err, "%s: CmdElectPrimary %s -> %s", stage, oldPri, nextPri)

		queueTCPWaitUntil(t, 12*time.Second, stage+" new primary open", func() bool {
			tNow := tc.coord.Table()
			curSR := tNow.Shards[sid]
			if curSR.Primary != nextPri || curSR.MinCommittedTerm < curSR.Term {
				return false
			}
			rep := tc.nodes[nextPri].Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != ModePrimary {
				return false
			}
			qg := tc.nodes[nextPri].QueueGroup(sid)
			if qg == nil || qg.IsFenced() || qg.Role() != queueengine.RolePrimary {
				return false
			}
			oldQG := tc.nodes[oldPri].QueueGroup(sid)
			return oldQG != nil && oldQG.Role() == queueengine.RoleFollower
		})
		_, err = tc.client.RefreshTable(ctx)
		require.NoError(t, err)
		failoverCount++

		assertAckedOpsSurviveOnPrimary(stage)
		assertFullRF3Parity(stage)
	}

	// Simulate a commit timeout where the RPC times out at the client while the
	// RF3 WAL commit succeeds, then execute a duplicate retry of the exact same
	// Enqueue and verify idempotent ErrDuplicateItem + exact RF3 parity.
	runCommitTimeoutDuplicateEnqueue := func(round int) {
		t.Helper()
		curPri := tc.coord.Table().Shards[sid].Primary
		priQG := tc.nodes[curPri].QueueGroup(sid)
		origHook := priQG.GetReplicationHook()
		require.NotNil(t, origHook)
		th := &qv2ParityTimeoutHook{next: origHook}
		priQG.SetReplicationHook(th)
		defer priQG.SetReplicationHook(origHook)

		nextItemID++
		ptr := ptrs[rng.IntN(numPtrs)]
		grp := groups[rng.IntN(numGroups)]
		isCold := round%2 == 1
		atMS := clk.NowMS() + int64(rng.IntN(50))
		if isCold {
			atMS = clk.NowMS() + 140_000 + int64(rng.IntN(500))
		}
		itemID := fmt.Appendf(nil, "timeout-dup-%04d", nextItemID)
		payload := qv2MakeRealisticPayload('T', nextItemID, 1)

		doneCh := th.Arm(180 * time.Millisecond)
		shortCtx, shortCancel := context.WithTimeout(ctx, 45*time.Millisecond)
		_, firstErr := tc.client.QueueEnqueue(shortCtx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  itemID,
			GroupID: grp,
			AtMS:    atMS,
			Payload: payload,
		})
		shortCancel()
		require.Error(t, firstErr, "round %d: short-timeout enqueue must time out while replication is delayed", round)

		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: timed out waiting for delayed RF3 commit to finish", round)
		}

		// Duplicate retry of the exact same item must observe ErrDuplicateItem
		// because the timed-out mutation actually committed on the RF3 quorum.
		retryResp, retryErr := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  itemID,
			GroupID: grp,
			AtMS:    atMS,
			Payload: payload,
		})
		require.ErrorIs(t, retryErr, stqueue.ErrDuplicateItem,
			"round %d: duplicate retry after commit timeout must observe ErrDuplicateItem", round)
		require.Equal(t, grp, retryResp.ExistingGroupID)

		k := stqueue.HashItemID(itemID)
		liveItems[k] = &trackedItem{
			key:     k,
			itemID:  itemID,
			ptr:     ptr,
			groupID: grp,
			atMS:    atMS,
			payload: payload,
		}
		timeoutCount++
	}

	// Execute 3 randomized deterministic waves separated by commit-timeout retries,
	// wall-clock advances (promoting cold items), and primary step-downs across all 3 nodes.
	const totalSteps = 75
	for step := 1; step <= totalSteps; step++ {
		if step == 18 || step == 42 || step == 64 {
			runCommitTimeoutDuplicateEnqueue(step)
		}
		if step == 25 || step == 50 || step == 72 {
			stepDownAndElectNext(fmt.Sprintf("failover-step-%d", step))
		}
		if step == 35 || step == 60 {
			// Advance clock slightly to make older cold items due while keeping
			// active confirmed leases well within their 600s TTL.
			clk.AdvanceWall(90 * time.Second)
			curPri := tc.coord.Table().Shards[sid].Primary
			if ms := tc.nodes[curPri].mountedShardFast(sid); ms != nil {
				tc.nodes[curPri].runQueueGroupLeaderTick(ctx, ms)
			}
		}

		op := rng.IntN(100)
		switch {
		case op < 38:
			// Hot or direct-to-cold enqueue (single or small batch, 1.5 KiB payloads).
			batchN := 1 + rng.IntN(3)
			reqs := make([]stqueue.EnqueueReq, batchN)
			for i := range batchN {
				nextItemID++
				ptr := ptrs[rng.IntN(numPtrs)]
				grp := groups[rng.IntN(numGroups)]
				atMS := clk.NowMS() + int64(rng.IntN(20))
				tag := byte('H')
				if rng.IntN(2) == 0 {
					atMS = clk.NowMS() + 80_000 + int64(rng.IntN(120_000))
					tag = 'C'
				}
				reqs[i] = stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  fmt.Appendf(nil, "rand-item-%05d", nextItemID),
					GroupID: grp,
					AtMS:    atMS,
					Payload: qv2MakeRealisticPayload(tag, nextItemID, 1),
				}
			}
			res, err := tc.client.QueueEnqueueBatch(ctx, reqs)
			require.NoError(t, err, "step %d enqueue batch", step)
			for i, r := range res {
				require.NoError(t, r.Err, "step %d enqueue batch[%d]", step, i)
				k := r.Resp.ItemIDHash
				liveItems[k] = &trackedItem{
					key:     k,
					itemID:  reqs[i].ItemID,
					ptr:     reqs[i].Pointer,
					groupID: reqs[i].GroupID,
					atMS:    reqs[i].AtMS,
					payload: reqs[i].Payload,
				}
			}

		case op < 58:
			// ClaimBatch + ConfirmLeaseBatch on a random pointer.
			ptr := ptrs[rng.IntN(numPtrs)]
			cb, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    3,
				LeaseTTLMS:  600_000,
				Provisional: true,
				ClientID:    fmt.Sprintf("parity-w-%d", step),
			})
			require.NoError(t, err, "step %d claim", step)
			if len(cb.Items) == 0 {
				continue
			}
			confReqs := make([]stqueue.ConfirmLeaseReq, len(cb.Items))
			for i, it := range cb.Items {
				confReqs[i] = stqueue.ConfirmLeaseReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					LeaseTTLMS:   600_000,
					ClientID:     fmt.Sprintf("parity-w-%d", step),
				}
			}
			cRes, err := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confReqs})
			require.NoError(t, err, "step %d confirm batch", step)
			for i, r := range cRes.Results {
				require.NoError(t, r.Err, "step %d confirm[%d]", step, i)
				it := cb.Items[i]
				tr, ok := liveItems[it.ItemIDHash]
				require.True(t, ok, "step %d claimed unknown item %x", step, it.ItemIDHash)
				require.Equal(t, tr.payload, it.Payload, "step %d claimed payload mismatch", step)
				tr.inProg = true
				tr.leaseTok = it.LeaseToken
				tr.logTok = it.LogicalToken
				tr.clientID = fmt.Sprintf("parity-w-%d", step)
			}

		case op < 74:
			// AckLeaseBatch on up to 3 currently confirmed leases.
			var batch []*trackedItem
			for _, it := range liveItems {
				if it.inProg {
					batch = append(batch, it)
					if len(batch) >= 3 {
						break
					}
				}
			}
			if len(batch) == 0 {
				continue
			}
			ackReqs := make([]stqueue.AckLeaseReq, len(batch))
			for i, it := range batch {
				ackReqs[i] = stqueue.AckLeaseReq{
					ItemIDHash:   it.key,
					LeaseToken:   it.leaseTok,
					LogicalToken: it.logTok,
					ClientID:     it.clientID,
				}
			}
			aRes, err := tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackReqs})
			require.NoError(t, err, "step %d ack batch", step)
			for i, r := range aRes.Results {
				require.NoError(t, r.Err, "step %d ack[%d]", step, i)
				delete(liveItems, batch[i].key)
			}

		case op < 88:
			// Requeue one confirmed lease (randomly to hot or direct-to-cold with new 1.5 KiB payload).
			var chosen *trackedItem
			for _, it := range liveItems {
				if it.inProg {
					chosen = it
					break
				}
			}
			if chosen == nil {
				continue
			}
			payloadVer++
			newAt := clk.NowMS() + int64(rng.IntN(25))
			if rng.IntN(2) == 0 {
				newAt = clk.NowMS() + 100_000 + int64(rng.IntN(50_000))
			}
			newPayload := qv2MakeRealisticPayload('R', nextItemID+uint64(step), payloadVer)
			require.NoError(t, tc.client.QueueRequeue(ctx, stqueue.RequeueReq{
				ItemIDHash:     chosen.key,
				LeaseToken:     chosen.leaseTok,
				LogicalToken:   chosen.logTok,
				NewAtMS:        newAt,
				Payload:        newPayload,
				ReplacePayload: true,
				ClientID:       chosen.clientID,
			}), "step %d requeue", step)
			chosen.inProg = false
			chosen.leaseTok = 0
			chosen.logTok = stqueue.LogicalLeaseToken{}
			chosen.atMS = newAt
			chosen.payload = newPayload

		case op < 94:
			// CancelItem on a random live non-inProg item.
			var chosen *trackedItem
			for _, it := range liveItems {
				if !it.inProg {
					chosen = it
					break
				}
			}
			if chosen == nil {
				continue
			}
			require.NoError(t, tc.client.QueueCancelItem(ctx, stqueue.CancelItemReq{
				Pointer:    chosen.ptr,
				ItemIDHash: chosen.key,
				GroupID:    chosen.groupID,
			}), "step %d cancel item", step)
			delete(liveItems, chosen.key)

		case op < 97:
			// CancelGroup on a random group, verify that a later job in the same
			// group runs, then rotate to a fresh group ID.
			gIdx := rng.IntN(numGroups)
			grp := groups[gIdx]
			require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
				GroupScope: groupScope,
				GroupID:    grp,
			}), "step %d cancel group", step)
			hasLazyCancels = true
			for k, it := range liveItems {
				if it.groupID == grp {
					delete(liveItems, k)
				}
			}
			late := &trackedItem{
				itemID:  fmt.Appendf(nil, "canceled-grp-probe-%d", step),
				ptr:     ptrs[0],
				groupID: grp,
				atMS:    clk.NowMS(),
				payload: qv2MakeRealisticPayload('X', uint64(step), 1),
			}
			late.key = stqueue.HashItemID(late.itemID)
			_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: late.ptr,
				ItemID:  late.itemID,
				GroupID: late.groupID,
				AtMS:    late.atMS,
				Payload: late.payload,
			})
			require.NoError(t, err, "step %d enqueue after cancel group", step)
			liveItems[late.key] = late
			nextGroupID++
			groups[gIdx] = qv2MakeULIDGroup(baseGroupTS+int64(nextGroupID)*10_000, nextGroupID)

		default:
			// CancelPointer (writes coldstore BulkCancel) on a pointer with no inProg items,
			// then rotate that slot to a fresh pointer so future enqueues succeed cleanly.
			pIdx := rng.IntN(numPtrs)
			ptr := ptrs[pIdx]
			hasInProg := false
			for _, it := range liveItems {
				if it.ptr == ptr && it.inProg {
					hasInProg = true
					break
				}
			}
			if hasInProg {
				continue
			}
			require.NoError(t, tc.client.QueueCancelPointer(ctx, ptr), "step %d cancel pointer", step)
			for k, it := range liveItems {
				if it.ptr == ptr {
					delete(liveItems, k)
				}
			}
			nextPtrIdx++
			ptrs[pIdx] = makeQueuePointerForGroup(groupScope, nextPtrIdx, 100+nextPtrIdx)
			allSeenPtrs = append(allSeenPtrs, ptrs[pIdx])
		}

		// Periodically flush spill buffers + SSTs on all replicas to exercise
		// mixed Pebble-indexed + buffered cold state under DeferEngineApply=true.
		if step%15 == 0 {
			curPri := tc.coord.Table().Shards[sid].Primary
			qv2WaitAllReplicasApplied(t, tc.nodes, tc.nodeOrder, sid, tc.nodes[curPri].QueueGroup(sid).CommittedLSN())
			for _, nid := range tc.nodeOrder {
				qg := tc.nodes[nid].QueueGroup(sid)
				p := qg.partition(partID)
				require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))
				_, err := qg.FlushColdPendingSST(ctx)
				require.NoError(t, err)
			}
			assertAllFollowersZeroColdReads(fmt.Sprintf("step-%d-sst-flush", step))
		}
	}

	require.GreaterOrEqual(t, timeoutCount, 3, "must exercise multiple commit-timeout duplicate retries")
	require.GreaterOrEqual(t, failoverCount, 3, "must rotate primary across all 3 nodes")

	checkpointAllAndAssertStrictParity := func(stage string) {
		t.Helper()
		curPri := tc.coord.Table().Shards[sid].Primary
		commitLSN := tc.nodes[curPri].QueueGroup(sid).CommittedLSN()
		qv2WaitAllReplicasApplied(t, tc.nodes, tc.nodeOrder, sid, commitLSN)
		for _, nid := range tc.nodeOrder {
			qg := tc.nodes[nid].QueueGroup(sid)
			require.NotNil(t, qg, "%s: node %s QueueGroup missing", stage, nid)
			_, err := qg.Checkpoint(ctx)
			require.NoError(t, err, "%s: node %s Checkpoint", stage, nid)
		}
		var inProgKeys []stqueue.ItemKey
		for k, it := range liveItems {
			if it.inProg {
				inProgKeys = append(inProgKeys, k)
			}
		}
		qv2AssertRF3LogicalParity(t, ctx, stage, tc.nodes, tc.nodeOrder, sid, partID, curPri, allSeenPtrs, inProgKeys, false)
		assertAllFollowersZeroColdReads(stage)
	}

	// Final full RF3 parity verification across Primary and both Followers,
	// followed by Checkpoint on all 3 nodes and strict ColdItems/LivePointers equality.
	assertAckedOpsSurviveOnPrimary("final-pre-drain")
	assertFullRF3Parity("final-pre-drain")
	checkpointAllAndAssertStrictParity("final-pre-drain-post-checkpoint")

	// Also exercise a bounded-range BulkCancel matching the earliest group ULID
	// timestamps via QueueBulkCancel, then verify exact RF3 parity again.
	bcStart := baseGroupTS
	bcEnd := baseGroupTS + 25_000
	require.NoError(t, tc.client.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
		GroupScope: groupScope,
		StartMS:    bcStart,
		EndMS:      bcEnd,
	}))
	hasLazyCancels = true
	for k, it := range liveItems {
		gid := it.groupID
		ts := int64(uint64(gid[0])<<40 | uint64(gid[1])<<32 | uint64(gid[2])<<24 |
			uint64(gid[3])<<16 | uint64(gid[4])<<8 | uint64(gid[5]))
		if ts >= bcStart && ts <= bcEnd {
			delete(liveItems, k)
		}
	}

	// Verify final post-BulkCancel survival and exact RF3 parity after Checkpoint.
	assertAckedOpsSurviveOnPrimary("post-bulk-cancel")
	assertFullRF3Parity("post-bulk-cancel")
	checkpointAllAndAssertStrictParity("post-bulk-cancel-post-checkpoint")
}
