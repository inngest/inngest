package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type delayedQueueRepHook struct {
	delay         time.Duration
	primary       *QueueGroup
	next          engine.ReplicationHook
	follower      *QueueGroup
	mu            sync.Mutex
	pending       []wal.Record
	doneLSNs      map[uint64]bool
	contigLSN     uint64
	inFlight      atomic.Int32
	maxInFlight   atomic.Int32
	replicatedLSN atomic.Uint64
}

func (h *delayedQueueRepHook) OnMutation(ctx context.Context, rec wal.Record) error {
	cur := h.inFlight.Add(1)
	for {
		prev := h.maxInFlight.Load()
		if cur <= prev || h.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer h.inFlight.Add(-1)

	if h.delay > 0 {
		tm := time.NewTimer(h.delay)
		select {
		case <-tm.C:
		case <-ctx.Done():
			tm.Stop()
			return ctx.Err()
		}
	}
	if h.next != nil {
		if err := h.next.OnMutation(ctx, rec); err != nil {
			return err
		}
	}
	var commitTo uint64
	h.mu.Lock()
	if h.follower != nil {
		h.pending = append(h.pending, rec)
	}
	if h.next == nil && h.primary != nil {
		if h.doneLSNs == nil {
			h.doneLSNs = make(map[uint64]bool)
		}
		if h.contigLSN == 0 && rec.LSN > 1 {
			h.contigLSN = h.primary.CommittedLSN()
		}
		h.doneLSNs[rec.LSN] = true
		for h.doneLSNs[h.contigLSN+1] {
			delete(h.doneLSNs, h.contigLSN+1)
			h.contigLSN++
		}
		commitTo = h.contigLSN
	}
	h.mu.Unlock()
	if commitTo > 0 && h.primary != nil {
		h.primary.SetCommittedLSN(commitTo)
	}
	for {
		prev := h.replicatedLSN.Load()
		if rec.LSN <= prev || h.replicatedLSN.CompareAndSwap(prev, rec.LSN) {
			break
		}
	}
	return nil
}

func (h *delayedQueueRepHook) replayToFollower() error {
	if h.follower == nil {
		return nil
	}
	h.mu.Lock()
	recs := append([]wal.Record(nil), h.pending...)
	h.pending = nil
	h.mu.Unlock()
	if len(recs) == 0 {
		return nil
	}
	// Sort by LSN because pipelined OnMutation calls finish concurrently.
	for i := 1; i < len(recs); i++ {
		for j := i; j > 0 && recs[j].LSN < recs[j-1].LSN; j-- {
			recs[j], recs[j-1] = recs[j-1], recs[j]
		}
	}
	maxLSN := recs[len(recs)-1].LSN
	if err := h.follower.ApplyReplicatedWithCommit(recs, maxLSN); err != nil {
		return err
	}
	return h.follower.FlushPendingReplicated()
}

func openTestPipelinedQueueGroup(
	t *testing.T,
	seed uint64,
	clk sys.Clock,
	role queueengine.Role,
	fenced bool,
	partCount int,
) (*QueueGroup, []partition.PartitionID) {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mp.Close() })

	openFS, removeFS := newSimColdLogFSFactory(seed + 100)
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:              1,
		NodeID:               fmt.Sprintf("pipe-node-%d", seed),
		WAL:                  w,
		MemDB:                mp.DBForGroup(1),
		Clock:                clk,
		StartFenced:          fenced,
		InitialRole:          role,
		CommitTracking:       true,
		DeferEngineApply:     true,
		ColdLogFSFactory:     openFS,
		ColdLogRemoveFS:      removeFS,
		ColdLogSegmentSize:   64 << 10,
		DirectColdLeadMS:     60_000,
		ColdLogDisableAdvise: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = qg.Close() })

	partIDs := make([]partition.PartitionID, partCount)
	epoch := partition.OwnershipEpoch(1)
	for i := range partCount {
		pid := partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + uint64(i+1))
		partIDs[i] = pid
		qg.meta.RecordCPKnownEpoch(pid, epoch)
		qg.meta.RecordCPActivatedEpoch(pid, epoch)
		_, err := qg.ensurePartition(context.Background(), pid, epoch, true, epoch)
		require.NoError(t, err)
	}
	return qg, partIDs
}

// TestNodeQueueV2PipelinedConfirmAckAndVolatileClaim verifies that 20+
// concurrent ConfirmLeaseBatch, AckLeaseBatch, CommitLease, Enqueue, and
// volatile ClaimBatch operations pipeline cleanly across a simulated 5ms WAL
// commit delay (completing in << 16*5ms), with zero cold double-leases, zero
// cold ack-resurrections, non-zero ColdReadsTotal/ColdReadBytesTotal, and exact
// follower parity.
func TestNodeQueuePipelinedConfirmAckAndVolatileClaim(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()

	pri, partIDs := openTestPipelinedQueueGroup(t, 4101, clk, queueengine.RolePrimary, false, 1)
	fol, _ := openTestPipelinedQueueGroup(t, 4102, clk, queueengine.RoleFollower, true, 1)
	partID := partIDs[0]
	epoch := partition.OwnershipEpoch(1)

	const commitDelay = 5 * time.Millisecond
	hook := &delayedQueueRepHook{delay: commitDelay, primary: pri, follower: fol}
	pri.SetReplicationHook(hook)

	nowMS := clk.NowMS()
	scope := makeQueueV2Scope16(0xCA01, 1)

	// 1. Seed 40 far-future cold items across 20 pointers (2 per pointer) so
	// concurrent ConfirmLeaseBatch / AckLeaseBatch / CommitLease / volatile ClaimBatch
	// exercise real coldlog reads and cold state transitions.
	const numPtrs = 20
	ptrs := make([]stqueue.PointerKey, numPtrs)
	enqReqs := make([]stqueue.EnqueueReq, 0, numPtrs*2)
	for i := range numPtrs {
		ptrs[i] = makeQueuePointerForGroup(scope, uint64(i+1), uint64(i+1))
		for j := range 2 {
			enqReqs = append(enqReqs, stqueue.EnqueueReq{
				Pointer: ptrs[i],
				ItemID:  fmt.Appendf(nil, "pipe-cold-%02d-%d", i, j),
				GroupID: makeQueueV2Scope16(0xCA02, uint64(i*2+j+1)),
				AtMS:    nowMS + 120_000 + int64(i*2+j),
				Payload: bytes.Repeat([]byte{byte('A' + (i % 26))}, 1536),
			})
		}
	}
	_, err := pri.EnqueueBatch(ctx, partID, epoch, enqReqs)
	require.NoError(t, err)
	require.NoError(t, pri.FlushPendingReplicatedContext(ctx))
	_, err = pri.Checkpoint(ctx)
	require.NoError(t, err)

	// Advance wall clock past direct-cold AtMS so all 40 cold items are due.
	clk.AdvanceWall(130 * time.Second)

	// Provisionally claim 1 cold item from each of the 20 pointers concurrently
	// (volatile ClaimBatch off stageMu).
	claimed := make([]queueengine.ClaimedItem, numPtrs)
	var claimWG sync.WaitGroup
	claimWG.Add(numPtrs)
	for i := range numPtrs {
		go func(idx int) {
			defer claimWG.Done()
			resp, cerr := pri.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
				Pointer:     ptrs[idx],
				MaxItems:    1,
				LeaseTTLMS:  30_000,
				Provisional: true,
				ClientID:    fmt.Sprintf("w-%d", idx),
			})
			require.NoError(t, cerr)
			require.Len(t, resp.Items, 1)
			claimed[idx] = resp.Items[0]
		}(i)
	}
	claimWG.Wait()

	// Verify coldlog Pread counting fired on primary cold reads!
	vmCold := pri.MetricsSnapshot()
	require.Positive(t, vmCold.ColdClaimReadsTotal)
	require.Positive(t, vmCold.ColdClaimReadBytesTotal)
	require.LessOrEqual(t, vmCold.ColdClaimReadBytesTotal, vmCold.ColdReadBytesTotal)
	require.Greater(t, vmCold.ColdReadsTotal, uint64(0), "ColdReadsTotal must be > 0 after cold claims")
	require.Greater(t, vmCold.ColdReadBytesTotal, uint64(0), "ColdReadBytesTotal must be > 0 after cold claims")

	// 2. Fire 20 concurrent ConfirmLeaseBatch + concurrent volatile ClaimBatch
	// against the SAME pointers + concurrent Enqueues and measure pipelined wall time!
	hook.maxInFlight.Store(0)
	confirmedTokens := make([]uint64, numPtrs)
	secondClaimed := make([]queueengine.ClaimedItem, numPtrs)
	var doubleLease atomic.Int64

	startConfirm := time.Now()
	var confirmWG sync.WaitGroup
	confirmWG.Add(numPtrs * 2)
	for i := range numPtrs {
		go func(idx int) {
			defer confirmWG.Done()
			res, cerr := pri.ConfirmLeaseBatch(ctx, partID, epoch, stqueue.ConfirmLeaseBatchReq{
				Items: []stqueue.ConfirmLeaseReq{{
					ItemIDHash: claimed[idx].ItemKey,
					LeaseToken: claimed[idx].Token.Token,
					LeaseTTLMS: 30_000,
					ClientID:   fmt.Sprintf("w-%d", idx),
				}},
			})
			require.NoError(t, cerr)
			require.Len(t, res.Results, 1)
			require.NoError(t, res.Results[0].Err)
			confirmedTokens[idx] = claimed[idx].Token.Token
		}(i)
		// Concurrent volatile ClaimBatch on the same pointer must claim ONLY item #1,
		// NEVER double-leasing item #0 while its ConfirmLeaseBatch applies!
		go func(idx int) {
			defer confirmWG.Done()
			resp, cerr := pri.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
				Pointer:     ptrs[idx],
				MaxItems:    2,
				LeaseTTLMS:  30_000,
				Provisional: true,
				ClientID:    fmt.Sprintf("claim2-%d", idx),
			})
			require.NoError(t, cerr)
			for _, it := range resp.Items {
				if it.ItemKey == claimed[idx].ItemKey {
					doubleLease.Add(1)
				}
				secondClaimed[idx] = it
			}
		}(i)
	}
	confirmWG.Wait()
	confirmElapsed := time.Since(startConfirm)
	t.Logf("20 concurrent ConfirmLeaseBatch + 20 volatile ClaimBatch (5ms commit delay): elapsed=%v, maxInFlight=%d",
		confirmElapsed, hook.maxInFlight.Load())

	require.Zero(t, doubleLease.Load(), "zero cold double-leases allowed during concurrent ConfirmLeaseBatch + ClaimBatch")
	require.GreaterOrEqual(t, hook.maxInFlight.Load(), int32(4), "ConfirmLeaseBatch must pipeline concurrently across WAL commit RTT")
	if !lockrank.Enabled {
		require.Less(t, confirmElapsed, 80*time.Millisecond,
			"20 pipelined confirms with 5ms delay must complete well below serialized 100ms (got %v)", confirmElapsed)
	}

	// Confirm the second batch of cold items as well.
	var confirm2WG sync.WaitGroup
	confirm2WG.Add(numPtrs)
	for i := range numPtrs {
		go func(idx int) {
			defer confirm2WG.Done()
			require.NotZero(t, secondClaimed[idx].Token.Token)
			res, cerr := pri.ConfirmLeaseBatch(ctx, partID, epoch, stqueue.ConfirmLeaseBatchReq{
				Items: []stqueue.ConfirmLeaseReq{{
					ItemIDHash: secondClaimed[idx].ItemKey,
					LeaseToken: secondClaimed[idx].Token.Token,
					LeaseTTLMS: 30_000,
					ClientID:   fmt.Sprintf("claim2-%d", idx),
				}},
			})
			require.NoError(t, cerr)
			require.Len(t, res.Results, 1)
			require.NoError(t, res.Results[0].Err)
		}(i)
	}
	confirm2WG.Wait()

	// 3. Fire 20 concurrent AckLeaseBatch + 10 concurrent CommitLease + 10 concurrent
	// Enqueue + 20 concurrent volatile ClaimBatch against the same pointers to verify
	// pipelining AND zero cold ack-resurrections!
	hook.maxInFlight.Store(0)
	var resurrection atomic.Int64
	ackedSet := make(map[stqueue.ItemKey]struct{}, numPtrs*2)
	for i := range numPtrs {
		ackedSet[claimed[i].ItemKey] = struct{}{}
		ackedSet[secondClaimed[i].ItemKey] = struct{}{}
	}

	startAck := time.Now()
	var ackWG sync.WaitGroup
	ackWG.Add(numPtrs * 3)
	for i := range numPtrs {
		go func(idx int) {
			defer ackWG.Done()
			res, aerr := pri.AckLeaseBatch(ctx, partID, epoch, stqueue.AckLeaseBatchReq{
				Items: []stqueue.AckLeaseReq{{
					ItemIDHash: claimed[idx].ItemKey,
					LeaseToken: confirmedTokens[idx],
					ClientID:   fmt.Sprintf("w-%d", idx),
				}},
			})
			require.NoError(t, aerr)
			require.Len(t, res.Results, 1)
			require.NoError(t, res.Results[0].Err)
		}(i)
		go func(idx int) {
			defer ackWG.Done()
			if idx%2 == 0 {
				_, _, cerr := pri.CommitLeaseWire(ctx, partID, epoch, stqueue.CommitLeaseReq{
					Ack: stqueue.AckLeaseReq{
						ItemIDHash: secondClaimed[idx].ItemKey,
						ClientID:   fmt.Sprintf("claim2-%d", idx),
					},
					Next: []stqueue.EnqueueReq{{
						Pointer: ptrs[idx],
						ItemID:  fmt.Appendf(nil, "commit-child-%02d", idx),
						AtMS:    clk.NowMS() + 5_000,
						Payload: []byte("child"),
					}},
				}, secondClaimed[idx].Token.Token)
				require.NoError(t, cerr)
			} else {
				_, aerr := pri.AckLeaseWire(ctx, partID, epoch, secondClaimed[idx].ItemKey, secondClaimed[idx].Token.Token, fmt.Sprintf("claim2-%d", idx), 0)
				require.NoError(t, aerr)
				_, eerr := pri.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
					Pointer: ptrs[idx],
					ItemID:  fmt.Appendf(nil, "pipe-enq-%02d", idx),
					AtMS:    clk.NowMS() + 5_000,
					Payload: []byte("enq"),
				})
				require.NoError(t, eerr)
			}
		}(i)
		go func(idx int) {
			defer ackWG.Done()
			for range 5 {
				resp, cerr := pri.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
					Pointer:     ptrs[idx],
					MaxItems:    4,
					LeaseTTLMS:  30_000,
					Provisional: true,
					ClientID:    "probe",
				})
				require.NoError(t, cerr)
				for _, it := range resp.Items {
					if _, wasAcked := ackedSet[it.ItemKey]; wasAcked {
						resurrection.Add(1)
					}
				}
			}
		}(i)
	}
	ackWG.Wait()
	ackElapsed := time.Since(startAck)
	t.Logf("20 AckLeaseBatch + 10 CommitLease + 10 Ack+Enqueue + 100 volatile ClaimBatch (5ms commit delay): elapsed=%v, maxInFlight=%d",
		ackElapsed, hook.maxInFlight.Load())

	require.Zero(t, resurrection.Load(), "zero cold ack-resurrections allowed")
	require.GreaterOrEqual(t, hook.maxInFlight.Load(), int32(4), "Ack/Commit/Enqueue must pipeline concurrently")
	if !lockrank.Enabled {
		require.Less(t, ackElapsed, 100*time.Millisecond,
			"pipelined ack+commit+enqueue batch must complete well below serialized 200ms (got %v)", ackElapsed)
	}

	// 4. Replay exact WAL log to follower and assert exact state parity with zero
	// follower cold reads or exact-index probes.
	require.NoError(t, pri.FlushPendingReplicatedContext(ctx))
	require.NoError(t, hook.replayToFollower())

	priStats := pri.Partition(partID).Stats()
	folStats := fol.Partition(partID).Stats()
	require.Equal(t, priStats.AppliedSeq, folStats.AppliedSeq, "follower AppliedSeq must match primary")
	require.Equal(t, priStats.HotItems, folStats.HotItems, "follower HotItems must match primary")
	require.Equal(t, priStats.ColdItems, folStats.ColdItems, "follower ColdItems must match primary")
	require.Equal(t, priStats.InProgItems, folStats.InProgItems, "follower InProgItems must match primary")
	require.Equal(t, int64(numPtrs), priStats.HotItems, "exactly 20 follow-up items (10 CommitLease + 10 Enqueue) must remain")
	require.Equal(t, int64(0), priStats.InProgItems, "all 40 leases must be acked")
	require.Equal(t, uint64(0), fol.FollowerColdPayloadReads(), "follower must perform 0 cold payload reads")
	require.Equal(t, uint64(0), fol.FollowerExactIndexProbes(), "follower must perform 0 exact-index probes")
}

// TestNodeQueueV2MultiPartitionBatchFanOut verifies that MsgQueueConfirmLeaseBatch
// and MsgQueueAckLeaseBatch fan out across 4 partitions concurrently (~1 RTT
// instead of 4x RTT) and preserve exact partial-failure index mapping.
func TestNodeQueueMultiPartitionBatchFanOut(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       1,
		numQueueShards: 1,
		queuePartCount: 4,
		rf:             1,
		clk:            clk,
	})

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	priNode := tc.nodes[tbl.Shards[sid].Primary]
	qg := priNode.QueueGroup(sid)
	require.NotNil(t, qg)

	partRows := tbl.PartitionsForGroup(sid)
	require.Len(t, partRows, 4)

	// Find one GroupScope routing to each of the 4 partitions.
	scopes := make([][16]byte, 4)
	ptrs := make([]stqueue.PointerKey, 4)
	for pi, pr := range partRows {
		found := false
		for salt := uint64(1); salt < 10_000; salt++ {
			cand := makeQueueV2Scope16(0x7F00+uint64(pi), salt)
			if row, _, ok := tbl.RouteQueueGroupPartition(cand); ok && row.PartitionID == pr.PartitionID {
				scopes[pi] = cand
				ptrs[pi] = makeQueuePointerForGroup(cand, uint64(pi+1), 1)
				found = true
				break
			}
		}
		require.True(t, found, "find scope for partition %d", pr.PartitionID)
	}

	// Enqueue 2 items per partition (1 for happy-path timing, 1 for partial-error test).
	nowMS := clk.NowMS()
	for pi := range 4 {
		for j := range 2 {
			_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptrs[pi],
				ItemID:  fmt.Appendf(nil, "fanout-p%d-i%d", pi, j),
				GroupID: makeQueueV2Scope16(0x7F50+uint64(pi), uint64(j+1)),
				AtMS:    nowMS,
				Payload: []byte("fanout-payload"),
			})
			require.NoError(t, err)
		}
	}

	// Claim both items from each partition provisionally.
	batch1Items := make([]stqueue.ClaimedItem, 4)
	batch2Items := make([]stqueue.ClaimedItem, 4)
	for pi := range 4 {
		cb, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrs[pi],
			MaxItems:    2,
			LeaseTTLMS:  30_000,
			Provisional: true,
			ClientID:    "fanout-client",
		})
		require.NoError(t, err)
		require.Len(t, cb.Items, 2)
		batch1Items[pi] = cb.Items[0]
		batch2Items[pi] = cb.Items[1]
	}

	// Install a 50ms commit RTT hook on the QueueGroup so sequential 4-partition
	// execution would take >= 200ms while concurrent fan-out takes ~1 RTT + OS fsync.
	const rttDelay = 50 * time.Millisecond
	origHook := qg.GetReplicationHook()
	hook := &delayedQueueRepHook{delay: rttDelay, primary: qg, next: origHook}
	qg.SetReplicationHook(hook)
	defer qg.SetReplicationHook(origHook)

	// 1. Multi-partition ConfirmLeaseBatch across all 4 partitions.
	confirmReqs := make([]stqueue.ConfirmLeaseReq, 4)
	for pi := range 4 {
		confirmReqs[pi] = stqueue.ConfirmLeaseReq{
			ItemIDHash: batch1Items[pi].ItemIDHash,
			LeaseToken: batch1Items[pi].LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "fanout-client",
		}
	}
	startConfirm := time.Now()
	cRes, err := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confirmReqs})
	confirmElapsed := time.Since(startConfirm)
	require.NoError(t, err)
	require.Len(t, cRes.Results, 4)
	for i, r := range cRes.Results {
		require.NoError(t, r.Err, "confirm item %d", i)
		require.Greater(t, r.LeaseExpiresAtMS, nowMS)
	}
	t.Logf("4-partition ConfirmLeaseBatch fan-out (50ms RTT): elapsed=%v, maxInFlight=%d",
		confirmElapsed, hook.maxInFlight.Load())
	require.GreaterOrEqual(t, hook.maxInFlight.Load(), int32(2), "4-partition ConfirmLeaseBatch must run partitions concurrently")
	require.Less(t, confirmElapsed, 3*rttDelay,
		"4-partition ConfirmLeaseBatch fan-out must complete in ~1 RTT (< 150ms vs 200ms+ sequential), got %v", confirmElapsed)

	// 2. Multi-partition AckLeaseBatch across all 4 partitions.
	hook.maxInFlight.Store(0)
	ackReqs := make([]stqueue.AckLeaseReq, 4)
	for pi := range 4 {
		ackReqs[pi] = stqueue.AckLeaseReq{
			ItemIDHash: batch1Items[pi].ItemIDHash,
			LeaseToken: batch1Items[pi].LeaseToken,
			ClientID:   "fanout-client",
		}
	}
	startAck := time.Now()
	aRes, err := tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackReqs})
	ackElapsed := time.Since(startAck)
	require.NoError(t, err)
	require.Len(t, aRes.Results, 4)
	for i, r := range aRes.Results {
		require.NoError(t, r.Err, "ack item %d", i)
	}
	t.Logf("4-partition AckLeaseBatch fan-out (50ms RTT): elapsed=%v, maxInFlight=%d",
		ackElapsed, hook.maxInFlight.Load())
	require.GreaterOrEqual(t, hook.maxInFlight.Load(), int32(2), "4-partition AckLeaseBatch must run partitions concurrently")
	require.Less(t, ackElapsed, 3*rttDelay,
		"4-partition AckLeaseBatch fan-out must complete in ~1 RTT (< 150ms vs 200ms+ sequential), got %v", ackElapsed)

	// 3. Partial-failure semantics: remove hook delay, freeze partition 1, then
	// send a 4-partition ConfirmLeaseBatch covering partitions [0, 1, 2, 3].
	// Partitions 0, 2, 3 must commit cleanly and index 1 must report the error.
	qg.SetReplicationHook(origHook)
	frozenPart := partRows[1]
	_, err = qg.FreezePartition(ctx, PartFreezeReq{
		GroupID:       sid,
		PartitionID:   frozenPart.PartitionID,
		ExpectedEpoch: frozenPart.OwnershipEpoch,
	})
	require.NoError(t, err)

	confirmReqs2 := make([]stqueue.ConfirmLeaseReq, 4)
	for pi := range 4 {
		confirmReqs2[pi] = stqueue.ConfirmLeaseReq{
			ItemIDHash: batch2Items[pi].ItemIDHash,
			LeaseToken: batch2Items[pi].LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "fanout-client",
		}
	}
	cRes2, err := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confirmReqs2})
	require.NoError(t, err, "partial failure with committed sibling partitions must return per-item results")
	require.Len(t, cRes2.Results, 4)
	require.NoError(t, cRes2.Results[0].Err)
	require.Error(t, cRes2.Results[1].Err, "frozen partition index 1 must carry mapped error")
	require.NoError(t, cRes2.Results[2].Err)
	require.NoError(t, cRes2.Results[3].Err)

	// Now test AckLeaseBatch partial-failure semantics across [0, 1, 2, 3]:
	// freeze partition 2 as well, then Ack [0, 2, 3] (index 1 was frozen/unconfirmed).
	frozenPart2 := partRows[2]
	_, err = qg.FreezePartition(ctx, PartFreezeReq{
		GroupID:       sid,
		PartitionID:   frozenPart2.PartitionID,
		ExpectedEpoch: frozenPart2.OwnershipEpoch,
	})
	require.NoError(t, err)

	ackReqs2 := []stqueue.AckLeaseReq{
		{ItemIDHash: batch2Items[0].ItemIDHash, LeaseToken: batch2Items[0].LeaseToken, ClientID: "fanout-client"},
		{ItemIDHash: batch2Items[2].ItemIDHash, LeaseToken: batch2Items[2].LeaseToken, ClientID: "fanout-client"},
		{ItemIDHash: batch2Items[3].ItemIDHash, LeaseToken: batch2Items[3].LeaseToken, ClientID: "fanout-client"},
	}
	aRes2, err := tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackReqs2})
	require.NoError(t, err, "partial AckLeaseBatch failure must preserve committed partitions")
	require.Len(t, aRes2.Results, 3)
	require.NoError(t, aRes2.Results[0].Err)
	require.Error(t, aRes2.Results[1].Err, "frozen partition 2 at index 1 must report error")
	require.NoError(t, aRes2.Results[2].Err)

	// 4. All-fail semantics: freeze remaining partitions 0 and 3 so every sub-partition
	// fails; top-level RPC error must be returned.
	_, err = qg.FreezePartition(ctx, PartFreezeReq{
		GroupID:       sid,
		PartitionID:   partRows[0].PartitionID,
		ExpectedEpoch: partRows[0].OwnershipEpoch,
	})
	require.NoError(t, err)
	_, err = qg.FreezePartition(ctx, PartFreezeReq{
		GroupID:       sid,
		PartitionID:   partRows[3].PartitionID,
		ExpectedEpoch: partRows[3].OwnershipEpoch,
	})
	require.NoError(t, err)
	_, err = tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{Items: ackReqs2})
	require.Error(t, err, "when all sub-partitions fail, top-level RPC error must be returned")
}

// TestNodeQueueV2ConcurrentFreezeStepDownTruncateMidPipeline verifies that
// FreezePartition, Fence/OnSteppedDown, and TruncateWAL arriving while 16+
// concurrent pipelined mutations are in flight never deadlock, never leak
// inFlightWrites, and cleanly fence subsequent writes.
func TestNodeQueueConcurrentFreezeStepDownTruncateMidPipeline(t *testing.T) {
	t.Run("FreezePartition_MidPipeline", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		qg, partIDs := openTestPipelinedQueueGroup(t, 4201, clk, queueengine.RolePrimary, false, 1)
		partID := partIDs[0]
		epoch := partition.OwnershipEpoch(1)

		hook := &delayedQueueRepHook{delay: 5 * time.Millisecond, primary: qg}
		qg.SetReplicationHook(hook)

		scope := makeQueueV2Scope16(0xF101, 1)
		const workers = 16
		ptrs := make([]stqueue.PointerKey, workers)
		claimed := make([]queueengine.ClaimedItem, workers)
		for i := range workers {
			ptrs[i] = makeQueuePointerForGroup(scope, uint64(i+1), 1)
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptrs[i],
				ItemID:  fmt.Appendf(nil, "frz-%02d", i),
				AtMS:    clk.NowMS(),
				Payload: []byte("frz"),
			})
			require.NoError(t, err)
			cb, err := qg.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
				Pointer:     ptrs[i],
				MaxItems:    1,
				LeaseTTLMS:  30_000,
				Provisional: true,
			})
			require.NoError(t, err)
			require.Len(t, cb.Items, 1)
			claimed[i] = cb.Items[0]
		}

		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				for j := range 3 {
					_, _ = qg.ConfirmLeaseBatch(ctx, partID, epoch, stqueue.ConfirmLeaseBatchReq{
						Items: []stqueue.ConfirmLeaseReq{{
							ItemIDHash: claimed[idx].ItemKey,
							LeaseToken: claimed[idx].Token.Token,
							LeaseTTLMS: 30_000,
						}},
					})
					_, _ = qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
						Pointer: ptrs[idx],
						ItemID:  fmt.Appendf(nil, "frz-more-%02d-%d", idx, j),
						AtMS:    clk.NowMS(),
						Payload: []byte("more"),
					})
					_, _ = qg.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
						Pointer:     ptrs[idx],
						MaxItems:    1,
						LeaseTTLMS:  30_000,
						Provisional: true,
					})
				}
			}(i)
		}

		// Trigger FreezePartition right in the middle of the pipeline wave.
		time.Sleep(3 * time.Millisecond)
		freezeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, err := qg.FreezePartition(freezeCtx, PartFreezeReq{
			GroupID:       qg.GroupID(),
			PartitionID:   partID,
			ExpectedEpoch: epoch,
		})
		require.NoError(t, err, "FreezePartition must drain in-flight pipelined writes without deadlock")

		wg.Wait()

		// Verify zero leaked inFlightWrites and strict ErrPartFrozen fencing.
		part := qg.partition(partID)
		drainCtx, drainCancel := context.WithTimeout(ctx, time.Second)
		defer drainCancel()
		require.NoError(t, part.WaitInFlightWrites(drainCtx), "inFlightWrites must return to 0")

		_, err = qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrs[0],
			ItemID:  []byte("after-freeze"),
			AtMS:    clk.NowMS(),
			Payload: []byte("x"),
		})
		require.ErrorIs(t, err, ErrPartFrozen)
	})

	t.Run("StepDown_And_Truncate_MidPipeline", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		qg, partIDs := openTestPipelinedQueueGroup(t, 4202, clk, queueengine.RolePrimary, false, 1)
		partID := partIDs[0]
		epoch := partition.OwnershipEpoch(1)

		// Gate replication so pipelined ops are actively parked in Phase 2 (off stageMu)
		// when Fence + OnSteppedDown + TruncateWAL fires.
		blockCh := make(chan struct{})
		entered := make(chan struct{}, 32)
		qg.SetReplicationHook(repHookFunc(func(rctx context.Context, _ wal.Record) error {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-blockCh:
				return engine.ErrFenced
			case <-rctx.Done():
				return rctx.Err()
			}
		}))

		scope := makeQueueV2Scope16(0xF201, 1)
		const workers = 16
		ptrs := make([]stqueue.PointerKey, workers)
		// Seed 1 committed record before blocking so we have a clean truncate anchor.
		ptrs[0] = makeQueuePointerForGroup(scope, 1, 1)
		qg.SetReplicationHook(rf1CommitHook{g: qg})
		_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrs[0],
			ItemID:  []byte("anchor-item"),
			AtMS:    clk.NowMS(),
			Payload: []byte("anchor"),
		})
		require.NoError(t, err)
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		anchorTerm, anchorLSN, _, anchorHash := qg.WALState()

		// Re-install blocking hook and fire 16 concurrent pipelined ops.
		qg.SetReplicationHook(repHookFunc(func(rctx context.Context, _ wal.Record) error {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-blockCh:
				return engine.ErrFenced
			case <-rctx.Done():
				return rctx.Err()
			}
		}))

		opCtx, opCancel := context.WithTimeout(ctx, 5*time.Second)
		defer opCancel()
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			ptrs[i] = makeQueuePointerForGroup(scope, uint64(i+1), 1)
			go func(idx int) {
				defer wg.Done()
				_, _ = qg.Enqueue(opCtx, partID, epoch, stqueue.EnqueueReq{
					Pointer: ptrs[idx],
					ItemID:  fmt.Appendf(nil, "sd-enq-%02d", idx),
					AtMS:    clk.NowMS(),
					Payload: []byte("sd"),
				})
			}(i)
		}

		// Wait for at least 4 concurrent ops to enter Phase 2 simultaneously.
		for range 4 {
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for pipelined ops to enter Phase 2")
			}
		}

		// Step down, fence, unblock replication with ErrFenced, and truncate uncommitted suffix.
		_, _, _, err = qg.Fence()
		require.NoError(t, err)
		qg.OnSteppedDown()
		close(blockCh)

		doneCh := make(chan struct{})
		go func() {
			wg.Wait()
			close(doneCh)
		}()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("pipelined ops deadlocked on Fence/StepDown")
		}

		require.NoError(t, qg.TruncateWAL(anchorTerm, anchorLSN, anchorHash))

		part := qg.partition(partID)
		drainCtx, drainCancel := context.WithTimeout(ctx, time.Second)
		defer drainCancel()
		require.NoError(t, part.WaitInFlightWrites(drainCtx), "inFlightWrites must return to 0 after step-down")

		_, err = qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrs[0],
			ItemID:  []byte("after-stepdown"),
			AtMS:    clk.NowMS(),
			Payload: []byte("x"),
		})
		require.Error(t, err)
		require.True(t, errors.Is(err, engine.ErrFenced) || errors.Is(err, queueengine.ErrNotPrimary),
			"expected ErrFenced or ErrNotPrimary after step-down, got %v", err)
	})
}

type repHookFunc func(ctx context.Context, rec wal.Record) error

func (f repHookFunc) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec)
}

// TestNodeQueueV2CommitLeaseLogicalFailRacingEnqueueNoFalseDuplicate verifies
// that when a pipelined CommitLease(Ack: A, Next: [X]) stages X into
// stagedItemKeys and then fails logically at apply time (because an earlier
// pipelined AckLease already consumed A), a concurrent Enqueue(X) waits for
// apply and succeeds rather than returning a false ErrDuplicateItem.
func TestNodeQueueCommitLeaseLogicalFailRacingEnqueueNoFalseDuplicate(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()
	qg, partIDs := openTestPipelinedQueueGroup(t, 4301, clk, queueengine.RolePrimary, false, 1)
	partID := partIDs[0]
	epoch := partition.OwnershipEpoch(1)

	qg.SetReplicationHook(rf1CommitHook{g: qg})

	scope := makeQueueV2Scope16(0xDD01, 1)
	ptr := makeQueuePointerForGroup(scope, 1, 1)
	nowMS := clk.NowMS()

	// Seed and confirm lease on item A.
	_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-A"),
		GroupID: makeQueueV2Scope16(0xDD02, 1),
		AtMS:    nowMS,
		Payload: []byte("payload-A"),
	})
	require.NoError(t, err)
	cb, err := qg.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "race-worker",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)
	leaseA := cb.Items[0]

	// Install a 25ms delayed commit hook so AckLease(A) and CommitLease(A -> X)
	// both stage into the WAL pipeline before AckLease(A) applies, and Enqueue(X)
	// races CommitLease's stagedItemKeys entry.
	hook := &delayedQueueRepHook{delay: 25 * time.Millisecond, primary: qg}
	qg.SetReplicationHook(hook)

	itemXID := []byte("item-X-from-race")
	itemXKey := stqueue.HashItemID(itemXID)
	reqX := stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  itemXID,
		GroupID: makeQueueV2Scope16(0xDD03, 1),
		AtMS:    nowMS,
		Payload: []byte("payload-X-winner"),
	}

	var (
		ackErr    error
		commitErr error
		enqErr    error
		wg        sync.WaitGroup
	)
	wg.Add(3)

	// 1. AckLease(A) stages first at LSN L1 and releases stageMu for Phase 2.
	go func() {
		defer wg.Done()
		ackErr = qg.AckLease(ctx, partID, epoch, queueengine.AckLeaseReq{
			ItemKey:  leaseA.ItemKey,
			Token:    leaseA.Token,
			ClientID: "race-worker",
		})
	}()

	// Wait until AckLease(A) has entered Phase 2 (inFlight >= 1) so it is staged
	// ahead of CommitLease(A -> X) but has not applied yet.
	require.Eventually(t, func() bool {
		return hook.inFlight.Load() >= 1
	}, 2*time.Second, time.Millisecond)

	// 2. CommitLease(Ack: A, Next: [X]) passes prevalidation (A still in inProg!),
	// stages at L2 (recording X in stagedItemKeys with mustWaitApply=true), and
	// releases stageMu for Phase 2. When L1+L2 apply, L2 fails with ErrInvalidLease.
	go func() {
		defer wg.Done()
		_, commitErr = qg.CommitLease(ctx, partID, epoch, queueengine.CommitLeaseReq{
			Ack: queueengine.AckLeaseReq{
				ItemKey:  leaseA.ItemKey,
				Token:    leaseA.Token,
				ClientID: "race-worker",
			},
			Next: []stqueue.EnqueueReq{reqX},
		})
	}()

	// Wait until CommitLease has staged X into stagedItemKeys.
	part := qg.partition(partID)
	require.Eventually(t, func() bool {
		_, ok := part.lookupStagedItemKey(itemXKey)
		return ok
	}, 2*time.Second, time.Millisecond)

	// 3. Concurrent Enqueue(X) hits stagedItemKeys (mustWaitApply=true), waits for
	// L2 to commit AND apply, sees CommitLease failed logically, and succeeds!
	go func() {
		defer wg.Done()
		_, enqErr = qg.Enqueue(ctx, partID, epoch, reqX)
	}()

	wg.Wait()
	require.NoError(t, ackErr, "AckLease(A) must succeed")
	require.ErrorIs(t, commitErr, stqueue.ErrInvalidLease, "CommitLease(A -> X) must fail logically after AckLease(A)")
	require.NoError(t, enqErr, "concurrent Enqueue(X) must NOT suffer false ErrDuplicateItem")

	// Verify X is durably present and claimable with exact payload.
	cbX, err := qg.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "verify-worker",
	})
	require.NoError(t, err)
	require.Len(t, cbX.Items, 1)
	require.Equal(t, itemXKey, cbX.Items[0].ItemKey)
	require.Equal(t, []byte("payload-X-winner"), cbX.Items[0].Payload)
}

func TestQueueGroupDefersColdSSTUntilMaintenance(t *testing.T) {
	for _, role := range []queueengine.Role{queueengine.RolePrimary, queueengine.RoleFollower} {
		t.Run(fmt.Sprint(role), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			g, ids := openTestPipelinedQueueGroup(t, 4401, clk, role, role == queueengine.RoleFollower, 1)
			cs := g.partition(ids[0]).coldStore
			put := func(seq uint64) {
				_, err := cs.PutDirectCold(ctx, coldstore.SpillEntry{
					QueueID: 1, AtMS: clk.NowMS() + 120000, ItemKey: stqueue.ItemKey{byte(seq)},
					EnqueueSeq: seq, WALSeq: seq, Payload: []byte("cold"),
				})
				require.NoError(t, err)
			}
			put(1)
			require.NoError(t, cs.FlushSpillBuffers(ctx))
			clk.Advance(coldstore.DefaultMaxPendingDeltaAge + time.Second)
			require.True(t, cs.NeedsSSTFlush())
			put(2)
			require.True(t, cs.NeedsSSTFlush())
			require.Zero(t, g.MetricsSnapshot().SSTIngestsTotal)
			flushed, err := g.FlushColdPendingSSTIfNeeded(ctx)
			require.NoError(t, err)
			require.True(t, flushed)
			require.False(t, cs.NeedsSSTFlush())
			require.Equal(t, uint64(1), g.MetricsSnapshot().SSTIngestsTotal)
		})
	}
}

func TestNodeQueueMaintKeepsYoungPendingDeltaScheduledUntilAgeFlush(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	leaseTTL := time.Hour
	maxDrift := 50 * time.Millisecond
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "mem-leader",
		LeaderAddr: "mem-leader",
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})
	mt := NewMemTransport(clk)

	nodeIDs := []string{"maint-n1", "maint-n2"}
	azs := []string{"az-a", "az-b"}
	addrs := map[string]string{
		"maint-n1": "maint-n1:9000",
		"maint-n2": "maint-n2:9000",
	}
	initNodes := make([]NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}
	_, err := coord.Propose(ctx, Command{
		Type:           CmdInit,
		Nodes:          initNodes,
		RF:             2,
		NumQueueShards: 1,
		LeaseTTLMS:     leaseTTL.Milliseconds(),
		MaxDriftMS:     maxDrift.Milliseconds(),
	})
	require.NoError(t, err)

	nodes := make(map[string]*Node, len(nodeIDs))
	for i, id := range nodeIDs {
		seed := uint64(4500 + i*100)
		nodeSeed := seed
		node, nerr := NewNode(NodeConfig{
			NodeID:      id,
			Addr:        addrs[id],
			AZ:          azs[i],
			BootID:      id + "-boot-1",
			Clock:       clk,
			Coordinator: coord,
			Transport:   mt.Client(addrs[id]),
			WALFS:       sim.NewSimFS(sim.NewRand(nodeSeed)),
			ShardFSFactory: func(shardID uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				s := nodeSeed + uint64(shardID)*17
				return sim.NewSimFS(sim.NewRand(s + 1)), sim.NewSimFS(sim.NewRand(s + 2)), sim.NewSimFS(sim.NewRand(s + 3)), nil
			},
			ReportInterval:              24 * time.Hour,
			KVCommitPersistInterval:     24 * time.Hour,
			KVSweepInterval:             24 * time.Hour,
			QueueLeaderInterval:         24 * time.Hour,
			QueueMaintInterval:          24 * time.Hour,
			RunMaintInterval:            -1,
			KeyTTL:                      24 * time.Hour,
			KVCacheBytes:                32 << 20,
			KVMinBlockCacheBytes:        4 << 20,
			KVMemTableBytes:             2 << 20,
			QueueUseMemCold:             true,
			QueueUseMemColdIndex:        true,
			QueueColdIndexMemTableBytes: 2 << 20,
			QueueDirectColdLeadMS:       60_000,
			QueueColdLogSegmentBytes:    64 << 10,
			QueueColdLogSealIdleAge:     50 * time.Millisecond,
		})
		require.NoError(t, nerr)
		nodes[id] = node
		mt.Register(addrs[id], node.HandleRPC)
	}
	t.Cleanup(func() {
		for _, id := range nodeIDs {
			_ = nodes[id].Close()
		}
	})

	tbl := coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	sid := tbl.QueueShardIDs[0]
	sr := tbl.Shards[sid]
	priID := sr.Primary
	var folID string
	for _, id := range nodeIDs {
		if id != priID {
			folID = id
			break
		}
	}
	require.NotEmpty(t, priID)
	require.NotEmpty(t, folID)

	priNode := nodes[priID]
	folNode := nodes[folID]

	// Start follower before primary so the initial term barrier replicates without backoff.
	require.NoError(t, folNode.Start(ctx))
	require.NoError(t, priNode.Start(ctx))

	require.Eventually(t, func() bool {
		clk.Advance(5 * time.Millisecond)
		rep := priNode.Replica(sid)
		qg := priNode.QueueGroup(sid)
		fqg := folNode.QueueGroup(sid)
		return rep != nil && rep.IsOpen() &&
			qg != nil && !qg.IsFenced() &&
			fqg != nil && !fqg.NeedsCatchup()
	}, 10*time.Second, 5*time.Millisecond)

	cli, err := NewClient(ClientConfig{
		Clock:       clk,
		Coordinator: coord,
		Transport:   mt.Client("client:9000"),
	})
	require.NoError(t, err)
	defer cli.Close()

	scope := findQueueGroupForShard(t, tbl, sid, 0xCA90)
	ptr := makeQueuePointerForGroup(scope, 1, 1)
	_, err = cli.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("young-delta-cold-1"),
		GroupID: makeQueueV2Scope16(0xCA91, 1),
		AtMS:    clk.NowMS() + 300_000,
		Payload: bytes.Repeat([]byte{'d'}, 1024),
	})
	require.NoError(t, err)

	type replicaCase struct {
		name string
		node *Node
		qg   *QueueGroup
		part *queueGroupPartition
	}
	replicas := []replicaCase{
		{name: "primary", node: priNode, qg: priNode.QueueGroup(sid)},
		{name: "follower", node: folNode, qg: folNode.QueueGroup(sid)},
	}

	// Ensure both primary and follower have applied the replicated enqueue and
	// flushed spill buffers into their active coldlog segment + pendingDelta.
	for i := range replicas {
		rc := &replicas[i]
		require.Eventually(t, func() bool {
			return rc.qg.CommittedLSN() >= priNode.QueueGroup(sid).CommittedLSN()
		}, 5*time.Second, 5*time.Millisecond, "%s did not receive replicated commit", rc.name)
		require.NoError(t, rc.qg.FlushPendingReplicatedContext(ctx))
		parts := rc.qg.sortedPartitionsSnapshot()
		require.NotEmpty(t, parts)
		for _, p := range parts {
			if p.coldStore != nil && p.coldStore.Stats().SpillPoolInUseBytes > 0 {
				rc.part = p
				break
			}
		}
		if rc.part == nil {
			for _, p := range parts {
				if p.coldStore != nil {
					require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))
					if p.coldStore.Stats().PendingDeltaEntries > 0 {
						rc.part = p
						break
					}
				}
			}
		} else {
			require.NoError(t, rc.part.coldStore.FlushSpillBuffers(ctx))
		}
		require.NotNil(t, rc.part, "%s must have a partition with pendingDelta", rc.name)
		require.Equal(t, uint64(1), rc.part.coldStore.Stats().PendingDeltaEntries, rc.name)
		require.False(t, rc.part.coldStore.NeedsSSTFlush(), rc.name)
		require.Positive(t, rc.part.coldStore.WALReclaimFloor(), rc.name)
	}

	// Advance clock past QueueColdLogSealIdleAge (50ms), well below DefaultMaxPendingDeltaAge (5s).
	clk.Advance(100 * time.Millisecond)

	// Pass 1 seals the idle segment; Pass 2 runs against the already-sealed segment
	// while pendingDelta is still young (< 5s). queueMaintDirty must stay scheduled
	// on both primary and follower.
	for _, rc := range replicas {
		rc.node.runQueueMaintPass(ctx)
		require.GreaterOrEqual(t, rc.qg.MetricsSnapshot().ColdLogSealedSegments, int64(1), "%s must seal idle segment", rc.name)
		require.Zero(t, rc.qg.MetricsSnapshot().SSTIngestsTotal, "%s must not flush young pendingDelta yet", rc.name)

		rc.node.queueMaintVisitedShards.Store(0)
		rc.node.runQueueMaintPass(ctx)
		require.Equal(t, uint64(1), rc.node.queueMaintVisitedShards.Load(), "%s pass 2 must visit shard", rc.name)
		require.Zero(t, rc.qg.MetricsSnapshot().SSTIngestsTotal, "%s pass 2 must still defer young pendingDelta", rc.name)
		require.False(t, rc.part.coldStore.NeedsSSTFlush(), rc.name)
		require.Equal(t, uint64(1), rc.part.coldStore.Stats().PendingDeltaEntries, rc.name)
		require.Positive(t, rc.part.coldStore.WALReclaimFloor(), rc.name)
		require.True(t, rc.qg.HasMaintenanceWork(), "%s HasMaintenanceWork must stay true for young pendingDelta", rc.name)
		require.Equal(t, 1, rc.node.queueMaintDirty.Len(), "%s shard must remain in queueMaintDirty", rc.name)
	}

	// Advance SimClock past DefaultMaxPendingDeltaAge. With zero new writes and
	// zero manual MarkDirty calls, the next runQueueMaintPass must flush the SST
	// and clear coldStore.WALReclaimFloor() on both primary and follower.
	clk.Advance(coldstore.DefaultMaxPendingDeltaAge + time.Second)
	for _, rc := range replicas {
		require.True(t, rc.part.coldStore.NeedsSSTFlush(), rc.name)
		rc.node.queueMaintVisitedShards.Store(0)
		rc.node.runQueueMaintPass(ctx)
		require.Equal(t, uint64(1), rc.node.queueMaintVisitedShards.Load(), "%s pass 3 must visit scheduled shard", rc.name)
		require.Equal(t, uint64(1), rc.qg.MetricsSnapshot().SSTIngestsTotal, "%s pass 3 must flush aged pendingDelta SST", rc.name)
		require.Zero(t, rc.part.coldStore.Stats().PendingDeltaEntries, rc.name)
		require.Zero(t, rc.part.coldStore.WALReclaimFloor(), "%s coldStore WALReclaimFloor must clear after SST flush", rc.name)

		// One follow-up pass observes idle state and drops the shard cleanly.
		rc.node.runQueueMaintPass(ctx)
		require.False(t, rc.qg.HasMaintenanceWork(), "%s must return to idle after SST flush", rc.name)
		require.Zero(t, rc.node.queueMaintDirty.Len(), "%s must drop from queueMaintDirty when idle", rc.name)
	}
}

// TestNodeQueueV2DeferEngineApplyStepDownMixedPipeline verifies that under
// production DeferEngineApply=true, when mixed pipelined mutations (Enqueue,
// ConfirmLeaseBatch, AckLeaseBatch, CommitLease) run concurrently and the leader
// steps down mid-pipeline, every acknowledged mutation survives intact on the
// newly promoted leader with exact state parity.
func TestNodeQueueDeferEngineApplyStepDownMixedPipeline(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()

	pri, partIDs := openTestPipelinedQueueGroup(t, 4601, clk, queueengine.RolePrimary, false, 1)
	fol, _ := openTestPipelinedQueueGroup(t, 4602, clk, queueengine.RoleFollower, true, 1)
	partID := partIDs[0]
	epoch := partition.OwnershipEpoch(1)

	// Replicate synchronously to follower inside the hook so every ACKed write
	// is genuinely durable on the follower before SetCommittedLSN fires.
	var (
		replMu      sync.Mutex
		stoppedRepl bool
		pendingRecs []wal.Record
		nextCommit  uint64
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
	)
	pri.SetReplicationHook(repHookFunc(func(rctx context.Context, rec wal.Record) error {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		tm := time.NewTimer(3 * time.Millisecond)
		select {
		case <-tm.C:
		case <-rctx.Done():
			tm.Stop()
			return rctx.Err()
		}

		replMu.Lock()
		if stoppedRepl {
			replMu.Unlock()
			return engine.ErrFenced
		}
		pendingRecs = append(pendingRecs, rec)
		// Sort pending records and ship contiguous prefix to follower.
		for i := 1; i < len(pendingRecs); i++ {
			for j := i; j > 0 && pendingRecs[j].LSN < pendingRecs[j-1].LSN; j-- {
				pendingRecs[j], pendingRecs[j-1] = pendingRecs[j-1], pendingRecs[j]
			}
		}
		var ship []wal.Record
		for len(pendingRecs) > 0 && pendingRecs[0].LSN == nextCommit+1 {
			ship = append(ship, pendingRecs[0])
			nextCommit = pendingRecs[0].LSN
			pendingRecs = pendingRecs[1:]
		}
		commitTo := nextCommit
		if len(ship) > 0 {
			if err := fol.ApplyReplicatedWithCommit(ship, commitTo); err != nil {
				replMu.Unlock()
				return err
			}
		}
		replMu.Unlock()

		if commitTo > 0 {
			pri.SetCommittedLSN(commitTo)
		}
		return nil
	}))

	scope := makeQueueV2Scope16(0xE101, 1)
	nowMS := clk.NowMS()
	const numPtrs = 12
	ptrs := make([]stqueue.PointerKey, numPtrs)
	seeded := make([]queueengine.ClaimedItem, numPtrs)

	// Seed 12 items and claim half provisionally (for ConfirmLeaseBatch) and
	// half as confirmed leases (for AckLeaseBatch / CommitLease).
	for i := range numPtrs {
		ptrs[i] = makeQueuePointerForGroup(scope, uint64(i+1), 1)
		_, err := pri.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptrs[i],
			ItemID:  fmt.Appendf(nil, "sd-seed-%02d", i),
			GroupID: makeQueueV2Scope16(0xE102, uint64(i+1)),
			AtMS:    nowMS,
			Payload: bytes.Repeat([]byte{'s'}, 256),
		})
		require.NoError(t, err)
	}
	require.NoError(t, pri.FlushPendingReplicatedContext(ctx))

	for i := range numPtrs {
		cb, err := pri.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
			Pointer:     ptrs[i],
			MaxItems:    1,
			LeaseTTLMS:  30_000,
			Provisional: i < 4,
			ClientID:    fmt.Sprintf("sd-w-%d", i),
		})
		require.NoError(t, err)
		require.Len(t, cb.Items, 1)
		seeded[i] = cb.Items[0]
	}

	var (
		ackMu         sync.Mutex
		ackedEnqueues = make(map[stqueue.ItemKey]stqueue.PointerKey)
		ackedConfirms = make(map[stqueue.ItemKey]bool)
		ackedRemovals = make(map[stqueue.ItemKey]bool)
		ackedCommitCh = make(map[stqueue.ItemKey]stqueue.PointerKey)
		anySucceeded  atomic.Int32
		wg            sync.WaitGroup
	)
	recordAck := func(fn func()) {
		ackMu.Lock()
		fn()
		ackMu.Unlock()
		anySucceeded.Add(1)
	}

	// Launch mixed concurrent pipelined operations.
	for i := range numPtrs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			switch {
			case idx < 4:
				res, err := pri.ConfirmLeaseBatch(ctx, partID, epoch, stqueue.ConfirmLeaseBatchReq{
					Items: []stqueue.ConfirmLeaseReq{{
						ItemIDHash: seeded[idx].ItemKey,
						LeaseToken: seeded[idx].Token.Token,
						LeaseTTLMS: 30_000,
						ClientID:   fmt.Sprintf("sd-w-%d", idx),
					}},
				})
				if err == nil && len(res.Results) == 1 && res.Results[0].Err == nil {
					recordAck(func() { ackedConfirms[seeded[idx].ItemKey] = true })
				}
			case idx < 8:
				res, err := pri.AckLeaseBatch(ctx, partID, epoch, stqueue.AckLeaseBatchReq{
					Items: []stqueue.AckLeaseReq{{
						ItemIDHash: seeded[idx].ItemKey,
						LeaseToken: seeded[idx].Token.Token,
						ClientID:   fmt.Sprintf("sd-w-%d", idx),
					}},
				})
				if err == nil && len(res.Results) == 1 && res.Results[0].Err == nil {
					recordAck(func() { ackedRemovals[seeded[idx].ItemKey] = true })
				}
			default:
				childID := fmt.Appendf(nil, "sd-commit-child-%02d", idx)
				childKey := stqueue.HashItemID(childID)
				_, _, err := pri.CommitLeaseWire(ctx, partID, epoch, stqueue.CommitLeaseReq{
					Ack: stqueue.AckLeaseReq{
						ItemIDHash: seeded[idx].ItemKey,
						ClientID:   fmt.Sprintf("sd-w-%d", idx),
					},
					Next: []stqueue.EnqueueReq{{
						Pointer: ptrs[idx],
						ItemID:  childID,
						GroupID: makeQueueV2Scope16(0xE103, uint64(idx+1)),
						AtMS:    nowMS,
						Payload: []byte("commit-child"),
					}},
				}, seeded[idx].Token.Token)
				if err == nil {
					recordAck(func() {
						ackedRemovals[seeded[idx].ItemKey] = true
						ackedCommitCh[childKey] = ptrs[idx]
					})
				}
			}
		}(i)

		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Appendf(nil, "sd-enq-%02d", idx)
			resp, err := pri.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptrs[idx],
				ItemID:  id,
				GroupID: makeQueueV2Scope16(0xE104, uint64(idx+1)),
				AtMS:    nowMS,
				Payload: []byte("enq-val"),
			})
			if err == nil {
				recordAck(func() { ackedEnqueues[resp.ItemKey] = ptrs[idx] })
			}
		}(i)
	}

	// Wait until pipelined traffic is actively executing, then step down leader mid-pipeline.
	require.Eventually(t, func() bool {
		return anySucceeded.Load() >= 4
	}, 5*time.Second, time.Millisecond)

	_, _, _, err := pri.Fence()
	require.NoError(t, err)
	pri.OnSteppedDown()
	replMu.Lock()
	stoppedRepl = true
	replMu.Unlock()

	wg.Wait()
	require.GreaterOrEqual(t, maxInFlight.Load(), int32(2), "mixed ops must pipeline concurrently")

	// Promote follower to new primary and verify every acknowledged mutation survived.
	require.NoError(t, fol.FlushPendingReplicatedContext(ctx))
	fol.Unfence(pri.Term() + 1)
	fol.OnBecamePrimary()
	fol.SetReplicationHook(rf1CommitHook{g: fol})

	for k, ptr := range ackedEnqueues {
		payload, found, gerr := fol.GetItemPayload(ctx, partID, epoch, ptr, k)
		require.NoError(t, gerr)
		require.True(t, found, "acknowledged Enqueue %x must survive on new leader", k)
		require.Equal(t, []byte("enq-val"), payload)
	}
	for k, ptr := range ackedCommitCh {
		payload, found, gerr := fol.GetItemPayload(ctx, partID, epoch, ptr, k)
		require.NoError(t, gerr)
		require.True(t, found, "acknowledged CommitLease child %x must survive on new leader", k)
		require.Equal(t, []byte("commit-child"), payload)
	}
	for k := range ackedConfirms {
		payload, gerr := fol.ReadLeasedPayload(ctx, partID, epoch, k)
		require.NoError(t, gerr, "acknowledged ConfirmLease %x must remain leased on new leader", k)
		require.Len(t, payload, 256)
	}
	for k := range ackedRemovals {
		_, gerr := fol.ReadLeasedPayload(ctx, partID, epoch, k)
		require.ErrorIs(t, gerr, stqueue.ErrNotFound, "acknowledged Ack/CommitLease removal %x must stay deleted on new leader", k)
	}
}

// TestNodeQueueV2DeferEngineApplyCommitTimeoutRetry verifies that under
// production DeferEngineApply=true, when an initial Enqueue times out waiting
// for quorum commit (returning ErrMutationOutcomeUnknown) and the WAL record
// subsequently commits asynchronously, a retry with the same ItemID cleanly
// observes ErrDuplicateItem without corrupting stagedItemKeys or diverging
// primary vs follower state.
func TestNodeQueueDeferEngineApplyCommitTimeoutRetry(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()

	pri, partIDs := openTestPipelinedQueueGroup(t, 4611, clk, queueengine.RolePrimary, false, 1)
	fol, _ := openTestPipelinedQueueGroup(t, 4612, clk, queueengine.RoleFollower, true, 1)
	partID := partIDs[0]
	epoch := partition.OwnershipEpoch(1)

	releaseCh := make(chan struct{})
	firstEntered := make(chan struct{}, 1)
	var firstDone atomic.Bool
	var committedRecs []wal.Record
	var mu sync.Mutex

	pri.SetReplicationHook(repHookFunc(func(rctx context.Context, rec wal.Record) error {
		if firstDone.CompareAndSwap(false, true) {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			// Simulate caller timeout while the replicated write commits asynchronously
			// after releaseCh is closed.
			go func(r wal.Record) {
				<-releaseCh
				mu.Lock()
				committedRecs = append(committedRecs, r)
				mu.Unlock()
				pri.SetCommittedLSN(r.LSN)
			}(rec)
			<-rctx.Done()
			return rctx.Err()
		}
		mu.Lock()
		committedRecs = append(committedRecs, rec)
		mu.Unlock()
		pri.SetCommittedLSN(rec.LSN)
		return nil
	}))

	scope := makeQueueV2Scope16(0xE201, 1)
	ptr := makeQueuePointerForGroup(scope, 1, 1)
	req := stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("timeout-retry-item-1"),
		GroupID: makeQueueV2Scope16(0xE202, 1),
		AtMS:    clk.NowMS(),
		Payload: []byte("timeout-payload"),
	}

	shortCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	_, err := pri.Enqueue(shortCtx, partID, epoch, req)
	require.Error(t, err)
	require.True(t, errors.Is(err, engine.ErrMutationOutcomeUnknown) || errors.Is(err, context.DeadlineExceeded),
		"expected timeout or ErrMutationOutcomeUnknown, got %v", err)

	// Start a retry while the first record is still uncommitted in stagedItemKeys,
	// then release the first commit. The retry must wait for commit and reject
	// cleanly with ErrDuplicateItem rather than double-enqueuing.
	retryDone := make(chan error, 1)
	go func() {
		_, rerr := pri.Enqueue(ctx, partID, epoch, req)
		retryDone <- rerr
	}()
	time.Sleep(10 * time.Millisecond)
	close(releaseCh)

	select {
	case rerr := <-retryDone:
		require.ErrorIs(t, rerr, stqueue.ErrDuplicateItem)
	case <-time.After(5 * time.Second):
		t.Fatal("retry Enqueue deadlocked after delayed commit")
	}

	require.NoError(t, pri.FlushPendingReplicatedContext(ctx))
	mu.Lock()
	recs := append([]wal.Record(nil), committedRecs...)
	mu.Unlock()
	require.NotEmpty(t, recs)
	require.NoError(t, fol.ApplyReplicatedWithCommit(recs, recs[len(recs)-1].LSN))
	require.NoError(t, fol.FlushPendingReplicatedContext(ctx))

	priStats := pri.Partition(partID).Stats()
	folStats := fol.Partition(partID).Stats()
	require.Equal(t, int64(1), priStats.HotItems)
	require.Equal(t, priStats.HotItems, folStats.HotItems)
	require.Equal(t, priStats.AppliedSeq, folStats.AppliedSeq)
}

// TestNodeQueueV2DeferEngineApplyDeleteWALPinNotClearedEarly verifies that
// under production DeferEngineApply=true, acknowledging a cold item keeps
// WALReclaimFloor pinned until Checkpoint flushes Pebble, so a crash before
// Checkpoint replays the delete cleanly with zero cold ack resurrection, and
// Checkpoint clears WALReclaimFloor back to 0.
func TestNodeQueueDeferEngineApplyDeleteWALPinNotClearedEarly(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))

	walFS := sim.NewSimFS(sim.NewRand(4621))
	metaFS := sim.NewSimFS(sim.NewRand(4622))
	openColdFS, removeColdFS := newSimColdLogFSFactory(4623)

	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()

	openQG := func() (*QueueGroup, *wal.WAL) {
		w, werr := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, werr)
		qg, qerr := OpenQueueGroup(QueueGroupConfig{
			GroupID:              1,
			NodeID:               "pin-node",
			WAL:                  w,
			MemDB:                mp.DBForGroup(1),
			MetaFS:               metaFS,
			Clock:                clk,
			StartFenced:          false,
			InitialRole:          queueengine.RolePrimary,
			CommitTracking:       true,
			DeferEngineApply:     true,
			ColdLogFSFactory:     openColdFS,
			ColdLogRemoveFS:      removeColdFS,
			ColdLogSegmentSize:   64 << 10,
			DirectColdLeadMS:     60_000,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, qerr)
		qg.SetReplicationHook(rf1CommitHook{g: qg})
		return qg, w
	}

	qg, w := openQG()
	partID := partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + 1)
	epoch := partition.OwnershipEpoch(1)
	qg.meta.RecordCPKnownEpoch(partID, epoch)
	qg.meta.RecordCPActivatedEpoch(partID, epoch)
	_, err = qg.ensurePartition(ctx, partID, epoch, true, epoch)
	require.NoError(t, err)

	scope := makeQueueV2Scope16(0xE301, 1)
	ptr := makeQueuePointerForGroup(scope, 1, 1)
	itemID := []byte("cold-delete-pin-item")
	_, err = qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  itemID,
		GroupID: makeQueueV2Scope16(0xE302, 1),
		AtMS:    clk.NowMS() + 120_000,
		Payload: bytes.Repeat([]byte{'p'}, 1024),
	})
	require.NoError(t, err)
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	_, err = qg.Checkpoint(ctx)
	require.NoError(t, err)
	require.Zero(t, qg.WALReclaimFloor(), "Checkpoint must clear initial WALReclaimFloor")

	// Advance clock so cold item is due, claim, confirm, and ack it.
	clk.Advance(130 * time.Second)
	cb, err := qg.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 30_000,
		ClientID:   "pin-worker",
	})
	require.NoError(t, err)
	require.Len(t, cb.Items, 1)
	require.True(t, cb.Items[0].IsCold)

	require.NoError(t, qg.AckLease(ctx, partID, epoch, queueengine.AckLeaseReq{
		ItemKey:  cb.Items[0].ItemKey,
		Token:    cb.Items[0].Token,
		ClientID: "pin-worker",
	}))
	ackLSN := qg.AppliedLSN()
	require.Positive(t, ackLSN)

	// Before Checkpoint, both group WALReclaimFloor and coldStore WALReclaimFloor
	// MUST remain pinned at <= ackLSN so WAL reclaim cannot discard the cold delete.
	groupFloor := qg.WALReclaimFloor()
	require.NotZero(t, groupFloor, "group WALReclaimFloor must stay pinned after cold AckLease before Checkpoint")
	require.LessOrEqual(t, groupFloor, ackLSN)

	part := qg.partition(partID)
	require.NotNil(t, part)
	coldFloor := part.coldStore.WALReclaimFloor()
	require.NotZero(t, coldFloor, "coldStore delete WAL pin must stay pinned before flush/Checkpoint")
	require.LessOrEqual(t, coldFloor, ackLSN)

	// Simulate abrupt crash without calling Checkpoint and reopen from WAL.
	require.NoError(t, qg.Close())
	require.NoError(t, w.Close())

	qg2, w2 := openQG()
	defer func() {
		_ = qg2.Close()
		_ = w2.Close()
	}()
	qg2.meta.RecordCPKnownEpoch(partID, epoch)
	qg2.meta.RecordCPActivatedEpoch(partID, epoch)
	qg2.MarkCPActivated(partID, epoch)
	require.NoError(t, qg2.FlushPendingReplicatedContext(ctx))

	// Replayed delete must hold: zero cold ack resurrection on ClaimBatch.
	cbAfter, err := qg2.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    4,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "post-crash",
	})
	require.NoError(t, err)
	require.Empty(t, cbAfter.Items, "acked cold item must not resurrect after crash replay")

	// Checkpoint on the recovered group clears WALReclaimFloor cleanly back to 0.
	_, err = qg2.Checkpoint(ctx)
	require.NoError(t, err)
	require.Zero(t, qg2.WALReclaimFloor(), "Checkpoint after recovery must clear WALReclaimFloor to 0")
}

// TestNodeQueueV2PipelinedStageApplyNoSkippedLSN verifies that atomic
// StageWithLSNHook applyQueue registration prevents concurrent Commit/Apply
// from advancing appliedGroupLSN past an in-flight staged LSN under heavy
// concurrent Enqueue + ClaimBatch + AckLease pipelining.
func TestNodeQueuePipelinedStageApplyNoSkippedLSN(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()
	qg, partIDs := openTestPipelinedQueueGroup(t, 4631, clk, queueengine.RolePrimary, false, 2)
	epoch := partition.OwnershipEpoch(1)

	qg.SetReplicationHook(rf1CommitHook{g: qg})

	stopApplier := make(chan struct{})
	var applierWG sync.WaitGroup
	applierWG.Add(1)
	go func() {
		defer applierWG.Done()
		for {
			select {
			case <-stopApplier:
				return
			default:
				_ = qg.PersistAndApplyCommitted()
			}
		}
	}()

	const workers = 8
	const iters = 30
	var (
		wg     sync.WaitGroup
		errMu  sync.Mutex
		opErrs []error
	)
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		opErrs = append(opErrs, err)
		errMu.Unlock()
	}

	wg.Add(workers)
	for w := range workers {
		partID := partIDs[w%len(partIDs)]
		ptr := makeQueuePointerForGroup(makeQueueV2Scope16(0xE400+uint64(w), 1), uint64(w+1), 1)
		go func(workerID int, pid partition.PartitionID, p stqueue.PointerKey) {
			defer wg.Done()
			for i := range iters {
				_, err := qg.Enqueue(ctx, pid, epoch, stqueue.EnqueueReq{
					Pointer: p,
					ItemID:  fmt.Appendf(nil, "no-skip-w%d-i%d", workerID, i),
					GroupID: makeQueueV2Scope16(0xE450+uint64(workerID), uint64(i+1)),
					AtMS:    clk.NowMS(),
					Payload: []byte("stage-hook-payload"),
				})
				if err != nil {
					recordErr(fmt.Errorf("enqueue w=%d i=%d: %w", workerID, i, err))
					return
				}
				cb, err := qg.ClaimBatch(ctx, pid, epoch, queueengine.ClaimBatchReq{
					Pointer:    p,
					MaxItems:   1,
					LeaseTTLMS: 30_000,
					ClientID:   fmt.Sprintf("w-%d", workerID),
				})
				if err != nil {
					recordErr(fmt.Errorf("claim w=%d i=%d: %w", workerID, i, err))
					return
				}
				if len(cb.Items) != 1 {
					recordErr(fmt.Errorf("claim w=%d i=%d: got %d items, want 1", workerID, i, len(cb.Items)))
					return
				}
				if err := qg.AckLease(ctx, pid, epoch, queueengine.AckLeaseReq{
					ItemKey:  cb.Items[0].ItemKey,
					Token:    cb.Items[0].Token,
					ClientID: fmt.Sprintf("w-%d", workerID),
				}); err != nil {
					recordErr(fmt.Errorf("ack w=%d i=%d: %w", workerID, i, err))
					return
				}
			}
		}(w, partID, ptr)
	}
	wg.Wait()
	close(stopApplier)
	applierWG.Wait()

	require.Empty(t, opErrs, "concurrent Enqueue+ClaimBatch+AckLease must suffer zero ErrMutationOutcomeUnknown or skipped LSNs")
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	for _, pid := range partIDs {
		st := qg.Partition(pid).Stats()
		require.Zero(t, st.HotItems, "partition %d must drain cleanly", pid)
		require.Zero(t, st.InProgItems, "partition %d must have 0 leaked leases", pid)
	}
}
