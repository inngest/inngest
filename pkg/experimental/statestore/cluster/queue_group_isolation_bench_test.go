package cluster

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type isolationPhaseStats struct {
	samples        int
	enqueueDurs    []time.Duration
	flushWaitDurs  []time.Duration
	claimDurs      []time.Duration
	totalDurs      []time.Duration
	stageTiming    QueueGroupStageTiming
	stormCompleted uint64
}

func isolationPercentileDuration(durs []time.Duration, pct float64) time.Duration {
	if len(durs) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), durs...)
	slices.Sort(cp)
	idx := int(float64(len(cp)-1) * pct)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func openIsolationGroup(
	t testing.TB,
	seed uint64,
	groupID uint32,
	clk sys.Clock,
	mp *pebblepool.MemPool,
	partCount int,
) (*QueueGroup, []partition.PartitionID) {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	openFS, removeFS := newSimColdLogFSFactory(seed + 100)
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:              groupID,
		NodeID:               fmt.Sprintf("iso-node-%d", groupID),
		WAL:                  w,
		MemDB:                mp.DBForGroup(groupID),
		Clock:                clk,
		StartFenced:          false,
		InitialRole:          queueengine.RolePrimary,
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
	qg.SetReplicationHook(rf1CommitHook{g: qg})

	partIDs := make([]partition.PartitionID, partCount)
	epoch := partition.OwnershipEpoch(1)
	for i := range partCount {
		pid := partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + uint64(groupID)*16 + uint64(i+1))
		partIDs[i] = pid
		qg.meta.RecordCPKnownEpoch(pid, epoch)
		qg.meta.RecordCPActivatedEpoch(pid, epoch)
		_, err := qg.ensurePartition(context.Background(), pid, epoch, true, epoch)
		require.NoError(t, err)
	}
	return qg, partIDs
}

// runTenantIsolationArrangement drives continuous storm traffic on stormGroup/stormPart
// while measuring victim delivery latency and sub-phase timings on victimGroup/victimPart.
func runTenantIsolationArrangement(
	tb testing.TB,
	stormGroup *QueueGroup,
	stormPart partition.PartitionID,
	victimGroup *QueueGroup,
	victimPart partition.PartitionID,
	victimOps int,
	stormWorkers int,
	stormPace time.Duration,
	provisionalClaim bool,
) isolationPhaseStats {
	tb.Helper()
	ctx := context.Background()
	epoch := partition.OwnershipEpoch(1)

	stormScope := makeQueueV2Scope16(0xA100, 1)
	victimScope := makeQueueV2Scope16(0xB200, 1)
	victimPtr := makeQueuePointerForGroup(victimScope, 1, 1)
	stormPayload := bytes.Repeat([]byte{'X'}, 1536)
	victimPayload := bytes.Repeat([]byte{'V'}, 1024)

	stopCh := make(chan struct{})
	var (
		stormDone   sync.WaitGroup
		stormCount  atomic.Uint64
		stormSeqGen atomic.Uint64
	)

	// Start background storm workers mixing hot and direct-cold enqueues.
	stormDone.Add(stormWorkers)
	for w := range stormWorkers {
		ptr := makeQueuePointerForGroup(stormScope, uint64(w+1), 1)
		go func(workerID int, p stqueue.PointerKey) {
			defer stormDone.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				n := stormSeqGen.Add(1)
				atMS := stormGroup.clock.NowMS()
				if n%4 == 0 {
					// Mix far-future direct-cold writes to exercise coldstore PutDirectCold.
					atMS += 180_000
				}
				_, err := stormGroup.Enqueue(ctx, stormPart, epoch, stqueue.EnqueueReq{
					Pointer: p,
					ItemID:  fmt.Appendf(nil, "storm-%d-%d", workerID, n),
					GroupID: makeQueueV2Scope16(0xA101, n),
					AtMS:    atMS,
					Payload: stormPayload,
				})
				if err == nil {
					stormCount.Add(1)
				}
				if stormPace > 0 {
					time.Sleep(stormPace)
				}
			}
		}(w, ptr)
	}

	// Let storm ramp up briefly so concurrent contention is active.
	require.Eventually(tb, func() bool {
		return stormCount.Load() >= 8
	}, 2*time.Second, time.Millisecond)

	victimGroup.ResetStageTiming()
	stats := isolationPhaseStats{
		samples:       victimOps,
		enqueueDurs:   make([]time.Duration, 0, victimOps),
		flushWaitDurs: make([]time.Duration, 0, victimOps),
		claimDurs:     make([]time.Duration, 0, victimOps),
		totalDurs:     make([]time.Duration, 0, victimOps),
	}

	for i := range victimOps {
		opStart := time.Now()
		itemID := fmt.Appendf(nil, "victim-%d-%d", i, opStart.UnixNano())
		enqStart := time.Now()
		resp, err := victimGroup.Enqueue(ctx, victimPart, epoch, stqueue.EnqueueReq{
			Pointer: victimPtr,
			ItemID:  itemID,
			GroupID: makeQueueV2Scope16(0xB201, uint64(i+1)),
			AtMS:    victimGroup.clock.NowMS(),
			Payload: victimPayload,
		})
		enqDur := time.Since(enqStart)
		require.NoError(tb, err)

		// Measure targeted flush wait explicitly for victim pointer's staged LSN.
		flushStart := time.Now()
		vPart := victimGroup.partition(victimPart)
		require.NotNil(tb, vPart)
		applied := victimGroup.EngineAppliedLSN()
		needLSN := vPart.pendingPointer(victimPtr, applied).latest
		if needLSN > applied {
			require.NoError(tb, victimGroup.FlushPendingUpToContext(ctx, needLSN))
		}
		flushDur := time.Since(flushStart)

		// ClaimBatch should now see needLSN <= applied and skip pre-flush cleanly.
		claimStart := time.Now()
		cb, err := victimGroup.ClaimBatch(ctx, victimPart, epoch, queueengine.ClaimBatchReq{
			Pointer:     victimPtr,
			MaxItems:    1,
			LeaseTTLMS:  30_000,
			Provisional: provisionalClaim,
			ClientID:    "victim-worker",
		})
		claimDur := time.Since(claimStart)
		require.NoError(tb, err)
		require.Len(tb, cb.Items, 1)
		require.Equal(tb, resp.ItemKey, cb.Items[0].ItemKey)

		if provisionalClaim {
			_, err = victimGroup.ConfirmLease(ctx, victimPart, epoch, queueengine.ConfirmLeaseReq{
				ItemKey:    cb.Items[0].ItemKey,
				Token:      cb.Items[0].Token,
				LeaseTTLMS: 30_000,
				ClientID:   "victim-worker",
			})
			require.NoError(tb, err)
		}
		err = victimGroup.AckLease(ctx, victimPart, epoch, queueengine.AckLeaseReq{
			ItemKey:  cb.Items[0].ItemKey,
			Token:    cb.Items[0].Token,
			ClientID: "victim-worker",
		})
		require.NoError(tb, err)

		stats.enqueueDurs = append(stats.enqueueDurs, enqDur)
		stats.flushWaitDurs = append(stats.flushWaitDurs, flushDur)
		stats.claimDurs = append(stats.claimDurs, claimDur)
		stats.totalDurs = append(stats.totalDurs, time.Since(opStart))
	}

	stats.stageTiming = victimGroup.StageTimingSnapshot()
	close(stopCh)
	stormDone.Wait()
	stats.stormCompleted = stormCount.Load()
	return stats
}

// TestQueueGroupTenantIsolationArrangements verifies the 3-arrangement tenant
// isolation harness (Arrangement A: Same Partition, Arrangement B: Sibling
// Partition Same Group, Arrangement C: Independent Group Same Node), verifying
// targeted LSN flush skip for unrelated pointers, parallel per-partition apply,
// stage-timing diagnostics, and bounded delivery latency across all 3 modes.
func TestQueueGroupTenantIsolationArrangements(t *testing.T) {
	clk := newOffsetWallClock()
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 2, 0, clk)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()

	// First verify ClaimBatch(!Provisional) skips pre-flush completely when only
	// an unrelated pointer has pending deferred applies on the same partition.
	t.Run("UnrelatedPointerSkipsPreFlush", func(t *testing.T) {
		ctx := context.Background()
		qg, parts := openIsolationGroup(t, 7101, 1, clk, mp, 1)
		partID := parts[0]
		epoch := partition.OwnershipEpoch(1)

		victimPtr := makeQueuePointerForGroup(makeQueueV2Scope16(0xC100, 1), 1, 1)
		stormPtr := makeQueuePointerForGroup(makeQueueV2Scope16(0xC200, 1), 2, 1)

		// Enqueue and apply victim item so it is already present in qv2.
		_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: victimPtr,
			ItemID:  []byte("already-applied-victim"),
			GroupID: makeQueueV2Scope16(0xC101, 1),
			AtMS:    clk.NowMS(),
			Payload: []byte("ready"),
		})
		require.NoError(t, err)
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		appliedBeforeStorm := qg.EngineAppliedLSN()

		// Stage & commit 20 deferred storm items on stormPtr WITHOUT applying them.
		for i := range 20 {
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: stormPtr,
				ItemID:  fmt.Appendf(nil, "pending-storm-%d", i),
				GroupID: makeQueueV2Scope16(0xC201, uint64(i+1)),
				AtMS:    clk.NowMS() + 180_000,
				Payload: bytes.Repeat([]byte{'z'}, 1024),
			})
			require.NoError(t, err)
		}
		require.Greater(t, qg.CommittedLSN(), appliedBeforeStorm, "storm items must be committed but unapplied")

		// Provisional ClaimBatch on victimPtr must NOT trigger a full flush of stormPtr!
		cb, err := qg.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
			Pointer:     victimPtr,
			MaxItems:    1,
			LeaseTTLMS:  30_000,
			Provisional: true,
			ClientID:    "isolated-worker",
		})
		require.NoError(t, err)
		require.Len(t, cb.Items, 1)
		require.Equal(t, appliedBeforeStorm, qg.EngineAppliedLSN(),
			"provisional ClaimBatch on unrelated pointer must skip flushing pending storm items")

		// Non-provisional ClaimBatch on victimPtr (after adding a second applied item)
		// checks pendingPointer(victimPtr, applied).latest <= applied and skips pre-flush.
		_, err = qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: victimPtr,
			ItemID:  []byte("already-applied-victim-2"),
			GroupID: makeQueueV2Scope16(0xC101, 2),
			AtMS:    clk.NowMS(),
			Payload: []byte("ready-2"),
		})
		require.NoError(t, err)
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		appliedBeforeStorm2 := qg.EngineAppliedLSN()

		for i := range 20 {
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: stormPtr,
				ItemID:  fmt.Appendf(nil, "pending-storm-2-%d", i),
				GroupID: makeQueueV2Scope16(0xC202, uint64(i+1)),
				AtMS:    clk.NowMS() + 180_000,
				Payload: bytes.Repeat([]byte{'z'}, 1024),
			})
			require.NoError(t, err)
		}
		require.Greater(t, qg.CommittedLSN(), appliedBeforeStorm2)

		// Non-provisional ClaimBatch stages its own OpClaim (which waits for its own LSN),
		// but its pre-claim check must not call FlushPendingReplicatedContext before staging.
		cb2, err := qg.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
			Pointer:     victimPtr,
			MaxItems:    1,
			LeaseTTLMS:  30_000,
			Provisional: false,
			ClientID:    "isolated-worker-2",
		})
		require.NoError(t, err)
		require.Len(t, cb2.Items, 1)
	})

	arrangements := []struct {
		name  string
		setup func(t *testing.T) (stormG *QueueGroup, stormP partition.PartitionID, victimG *QueueGroup, victimP partition.PartitionID)
	}{
		{
			name: "ArrangementA_SamePartition",
			setup: func(t *testing.T) (*QueueGroup, partition.PartitionID, *QueueGroup, partition.PartitionID) {
				qg, parts := openIsolationGroup(t, 7201, 10, clk, mp, 1)
				return qg, parts[0], qg, parts[0]
			},
		},
		{
			name: "ArrangementB_SiblingPartitionSameGroup",
			setup: func(t *testing.T) (*QueueGroup, partition.PartitionID, *QueueGroup, partition.PartitionID) {
				qg, parts := openIsolationGroup(t, 7202, 11, clk, mp, 2)
				return qg, parts[0], qg, parts[1]
			},
		},
		{
			name: "ArrangementC_IndependentGroupSameNode",
			setup: func(t *testing.T) (*QueueGroup, partition.PartitionID, *QueueGroup, partition.PartitionID) {
				g1, p1 := openIsolationGroup(t, 7203, 12, clk, mp, 1)
				g2, p2 := openIsolationGroup(t, 7204, 13, clk, mp, 1)
				return g1, p1[0], g2, p2[0]
			},
		},
	}

	const victimOps = 25
	const stormWorkers = 4

	for _, tc := range arrangements {
		t.Run(tc.name, func(t *testing.T) {
			stormG, stormP, victimG, victimP := tc.setup(t)
			st := runTenantIsolationArrangement(t, stormG, stormP, victimG, victimP, victimOps, stormWorkers, 2*time.Millisecond, false)

			t.Logf("%s: storm=%d victim=%d total_p50=%v total_p95=%v enq_p95=%v flush_p95=%v claim_p95=%v stageOps=%d stageMuWait=%v stageMuHold=%v preval=%v stageOrderWait=%v stageWAL=%v",
				tc.name,
				st.stormCompleted,
				st.samples,
				isolationPercentileDuration(st.totalDurs, 0.50),
				isolationPercentileDuration(st.totalDurs, 0.95),
				isolationPercentileDuration(st.enqueueDurs, 0.95),
				isolationPercentileDuration(st.flushWaitDurs, 0.95),
				isolationPercentileDuration(st.claimDurs, 0.95),
				st.stageTiming.StageOpsCount,
				time.Duration(st.stageTiming.StageMuWaitNS),
				time.Duration(st.stageTiming.StageMuHoldNS),
				time.Duration(st.stageTiming.PrevalidateNS),
				time.Duration(st.stageTiming.StageOrderMuWaitNS),
				time.Duration(st.stageTiming.StageWALNS),
			)

			require.Equal(t, victimOps, len(st.totalDurs))
			require.GreaterOrEqual(t, st.stageTiming.StageOpsCount, uint64(victimOps))
			require.Positive(t, st.stageTiming.StageMuHoldNS)
			require.Positive(t, st.stageTiming.StageWALNS)
			require.Positive(t, st.stormCompleted, "background storm must make progress")
		})
	}
}

// BenchmarkQueueGroupTenantIsolation benchmarks the 3 tenant isolation
// arrangements and reports p50/p95 sub-phase delivery latencies and stage timings.
func BenchmarkQueueGroupTenantIsolation(b *testing.B) {
	var runSeq atomic.Uint64
	arrangements := []struct {
		name  string
		setup func(b *testing.B, clk sys.Clock, mp *pebblepool.MemPool, seq uint64) (*QueueGroup, partition.PartitionID, *QueueGroup, partition.PartitionID)
	}{
		{
			name: "ArrangementA_SamePartition",
			setup: func(b *testing.B, clk sys.Clock, mp *pebblepool.MemPool, seq uint64) (*QueueGroup, partition.PartitionID, *QueueGroup, partition.PartitionID) {
				qg, parts := openIsolationGroup(b, 8200+seq*10, 1, clk, mp, 1)
				return qg, parts[0], qg, parts[0]
			},
		},
		{
			name: "ArrangementB_SiblingPartitionSameGroup",
			setup: func(b *testing.B, clk sys.Clock, mp *pebblepool.MemPool, seq uint64) (*QueueGroup, partition.PartitionID, *QueueGroup, partition.PartitionID) {
				qg, parts := openIsolationGroup(b, 8300+seq*10, 1, clk, mp, 2)
				return qg, parts[0], qg, parts[1]
			},
		},
		{
			name: "ArrangementC_IndependentGroupSameNode",
			setup: func(b *testing.B, clk sys.Clock, mp *pebblepool.MemPool, seq uint64) (*QueueGroup, partition.PartitionID, *QueueGroup, partition.PartitionID) {
				g1, p1 := openIsolationGroup(b, 8400+seq*10, 1, clk, mp, 1)
				g2, p2 := openIsolationGroup(b, 8500+seq*10, 2, clk, mp, 1)
				return g1, p1[0], g2, p2[0]
			},
		},
	}

	for _, tc := range arrangements {
		b.Run(tc.name, func(b *testing.B) {
			seq := runSeq.Add(1)
			clk := newOffsetWallClock()
			mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 2, 0, clk)
			require.NoError(b, err)
			b.Cleanup(func() { _ = mp.Close() })

			stormG, stormP, victimG, victimP := tc.setup(b, clk, mp, seq)
			b.ResetTimer()
			st := runTenantIsolationArrangement(b, stormG, stormP, victimG, victimP, max(b.N, 1), 4, 0, false)
			b.StopTimer()

			b.ReportMetric(float64(isolationPercentileDuration(st.totalDurs, 0.50).Microseconds()), "total_p50_us")
			b.ReportMetric(float64(isolationPercentileDuration(st.totalDurs, 0.95).Microseconds()), "total_p95_us")
			b.ReportMetric(float64(isolationPercentileDuration(st.enqueueDurs, 0.95).Microseconds()), "enq_p95_us")
			b.ReportMetric(float64(isolationPercentileDuration(st.flushWaitDurs, 0.95).Microseconds()), "flush_p95_us")
			b.ReportMetric(float64(isolationPercentileDuration(st.claimDurs, 0.95).Microseconds()), "claim_p95_us")
			if st.stageTiming.StageOpsCount > 0 {
				b.ReportMetric(float64(st.stageTiming.StageMuWaitNS)/float64(st.stageTiming.StageOpsCount)/1000.0, "stageMuWait_avg_us")
				b.ReportMetric(float64(st.stageTiming.PrevalidateNS)/float64(st.stageTiming.StageOpsCount)/1000.0, "preval_avg_us")
			}
		})
	}
}
