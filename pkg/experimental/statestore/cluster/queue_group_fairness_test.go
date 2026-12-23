package cluster

import (
	"context"
	"fmt"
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

func openFairnessTestQueueGroup(
	t *testing.T,
	clk sys.Clock,
	seed uint64,
	readyOpts *queueengine.ReadyHubOptions,
	deferApply bool,
	partIDs ...partition.PartitionID,
) *QueueGroup {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mp.Close() })

	openFS, removeFS := newSimColdLogFSFactory(seed + 1)
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:              1,
		NodeID:               fmt.Sprintf("fair-n-%d", seed),
		WAL:                  w,
		MemDB:                mp.DBForGroup(1),
		Clock:                clk,
		InitialRole:          queueengine.RolePrimary,
		CommitTracking:       false,
		DeferEngineApply:     deferApply,
		ColdLogFSFactory:     openFS,
		ColdLogRemoveFS:      removeFS,
		DirectColdLeadMS:     60_000,
		ColdLogDisableAdvise: true,
		ReadyHubOpts:         readyOpts,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = qg.Close() })

	ctx := context.Background()
	if len(partIDs) == 0 {
		partIDs = []partition.PartitionID{defaultQueuePartitionIDForGroup(1)}
	}
	epoch := partition.OwnershipEpoch(1)
	for _, pid := range partIDs {
		qg.meta.RecordCPKnownEpoch(pid, epoch)
		qg.meta.RecordCPActivatedEpoch(pid, epoch)
		_, err = qg.ensurePartition(ctx, pid, epoch, true, epoch)
		require.NoError(t, err)
	}
	return qg
}

type claimScanClock struct {
	*offsetWallClock
	remaining  atomic.Int64
	beforeWait func()
}

func (c *claimScanClock) MonoNow() time.Duration {
	// the first read sets the deadline.  the second read follows the
	// empty scan and precedes waiter registration.
	if c.remaining.Add(-1) == 0 {
		c.beforeWait()
	}
	return c.offsetWallClock.MonoNow()
}

func TestQueueGroupDeferredCommitDuringClaimScan(t *testing.T) {
	ctx := context.Background()
	clk := &claimScanClock{offsetWallClock: newOffsetWallClock()}
	g := openFairnessTestQueueGroup(t, clk, 54013, &queueengine.ReadyHubOptions{Clock: clk}, true, 1)
	ptr := makeTestPtr(201, 1)
	clk.beforeWait = func() {
		_, err := g.Enqueue(ctx, 1, 1, makeTestEnqueueReq(ptr, "during-scan", clk.NowMS()-1, []byte("a")))
		require.NoError(t, err)
		require.True(t, g.rt.CommittedLSN() > g.rt.AppliedLSN())
	}
	clk.remaining.Store(2)
	start := time.Now()
	_, got, err := g.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{
		MaxItems: 1, ClientID: "w", Provisional: true, MaxWait: 5 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	require.Equal(t, ptr, got.Pointer)
	require.Less(t, time.Since(start), 2*time.Second, "claim must flush without waiting for the poll timeout")
}

func TestQueueGroupDeferredWakeDoesNotSuppressReadiness(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()
	g := openFairnessTestQueueGroup(t, clk, 54014, &queueengine.ReadyHubOptions{Clock: clk}, true, 1, 2)
	h := newNodeQueueWakeHub(clk)
	defer h.Close()
	g.ReadyHub().SetWakeSink(func(wake int) { h.SignalShard(1, wake) })
	g.ReadyHub().SetExternalWaiterCheck(h.HasWaiters)
	enqueue := func(pid partition.PartitionID, ptr stqueue.PointerKey, id string) {
		t.Helper()
		_, err := g.Enqueue(ctx, pid, 1, makeTestEnqueueReq(ptr, id, clk.NowMS()-1, []byte("a")))
		require.NoError(t, err)
	}
	before := h.Snapshot(nil)
	enqueue(1, makeTestPtr(201, 1), "first")
	committed := h.Snapshot(nil)
	require.Greater(t, committed.globalSeq, before.globalSeq, "commit must prompt a flush")
	require.NoError(t, g.FlushPendingReplicatedContext(ctx))
	require.Greater(t, h.Snapshot(nil).globalSeq, committed.globalSeq, "apply must signal workers that missed commit")

	pid, got, err := g.claimWorkAnyPartitionForNode(ctx, stqueue.ClaimWorkReq{
		MaxItems: 1, ClientID: "w", Provisional: true, LeaseTTLMS: 10000,
	}, nil)
	require.NoError(t, err)
	require.Len(t, got.Items, 1)
	enqueue(2, makeTestPtr(202, 2), "other")
	snap := h.Snapshot(nil)
	g.ReleaseVolatileTokens(pid, got.Items)
	require.True(t, g.ReadyHub().HasDueWork(clk.NowMS(), 0))
	sid, err := h.Wait(ctx, snap, nil, clk.NowMS(), 0, time.Second)
	require.NoError(t, err)
	require.Equal(t, uint32(1), sid, "a pending enqueue on another partition must not silence release")
}

func TestQueueGroupFairness_SaturatedReadyHubRotateProbeHotAndCold(t *testing.T) {
	t.Run("InlineFallbackAdmitsOverflowHotAndCold", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)

		readyOpts := &queueengine.ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               16,
			MaxEntriesPerScope:       4,
			MaxEntriesPerL1:          8,
			OverflowProbeInterval:    2,
			RotationDispatchInterval: 2,
		}
		qg := openFairnessTestQueueGroup(t, clk, 7101, readyOpts, false, partID)

		t0 := clk.NowMS()
		noisyAcct := makeQueueV2Scope16(0xA101, 1)
		noisyFn := makeQueueV2Scope16(0xA102, 1)

		// Fill ReadyHub past cap with noisy high-cardinality pointers at t0.
		const noisyPtrs = 60
		for i := range noisyPtrs {
			ptr := stqueue.PointerKey{
				Scope: stqueue.ScopePath{
					L1: noisyAcct,
					L2: makeQueueV2Scope16(0xA103, 1),
					L3: makeQueueV2Scope16(0xA104, 1),
					L4: noisyFn,
				},
				BucketVer: 1,
				BucketID:  1,
				KeyHash:   uint64(i + 1),
			}
			for j := range 3 {
				_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  fmt.Appendf(nil, "noisy-%03d-%d", i, j),
					GroupID: makeQueueV2Scope16(0xA105, uint64(i*10+j+1)),
					AtMS:    t0,
					Payload: []byte("noisy-hot"),
				})
				require.NoError(t, err)
			}
		}
		require.True(t, qg.ReadyHub().IsOverflowed(), "ReadyHub must be overflowed under saturation")

		// Enqueue quiet-tenant hot pointers with a slightly newer AtMS so they
		// land in overflow behind the noisy backlog.
		const quietHotCount = 4
		quietHotPtrs := make(map[stqueue.PointerKey]bool, quietHotCount)
		for i := range quietHotCount {
			ptr := stqueue.PointerKey{
				Scope: stqueue.ScopePath{
					L1: makeQueueV2Scope16(0xB101, uint64(i+1)),
					L2: makeQueueV2Scope16(0xB102, uint64(i+1)),
					L3: makeQueueV2Scope16(0xB103, uint64(i+1)),
					L4: makeQueueV2Scope16(0xB104, uint64(i+1)),
				},
				BucketVer: 1,
				BucketID:  1,
				KeyHash:   uint64(1000 + i),
			}
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "quiet-hot-%d", i),
				GroupID: makeQueueV2Scope16(0xB105, uint64(i+1)),
				AtMS:    t0 + 500,
				Payload: []byte("quiet-hot"),
			})
			require.NoError(t, err)
			quietHotPtrs[ptr] = false
		}

		// Enqueue scheduled direct-cold pointers and advance the clock so they
		// become newly due while the older noisy hot backlog still saturates ReadyHub.
		const quietColdCount = 4
		quietColdPtrs := make(map[stqueue.PointerKey]bool, quietColdCount)
		for i := range quietColdCount {
			ptr := stqueue.PointerKey{
				Scope: stqueue.ScopePath{
					L1: makeQueueV2Scope16(0xC101, uint64(i+1)),
					L2: makeQueueV2Scope16(0xC102, uint64(i+1)),
					L3: makeQueueV2Scope16(0xC103, uint64(i+1)),
					L4: makeQueueV2Scope16(0xC104, uint64(i+1)),
				},
				BucketVer: 1,
				BucketID:  1,
				KeyHash:   uint64(2000 + i),
			}
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "quiet-cold-%d", i),
				GroupID: makeQueueV2Scope16(0xC105, uint64(i+1)),
				AtMS:    t0 + 100_000 + int64(i*10),
				Payload: []byte("quiet-cold"),
			})
			require.NoError(t, err)
			quietColdPtrs[ptr] = false
		}
		_, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)

		clk.AdvanceWall(110 * time.Second)
		require.True(t, qg.ReadyHub().IsOverflowed())

		// Drive bounded claims (far fewer than the 180 noisy items) and verify
		// rotating overflow probes fire and admit all quiet hot and cold pointers.
		claimedQuietHot := 0
		claimedQuietCold := 0
		const maxClaims = 60
		for step := 0; step < maxClaims && (claimedQuietHot < quietHotCount || claimedQuietCold < quietColdCount); step++ {
			resp, cerr := qg.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
				ClientID:   "fair-worker",
				MaxItems:   1,
				LeaseTTLMS: 10_000,
			})
			require.NoError(t, cerr)
			require.NotEmpty(t, resp.Items, "claim %d returned empty while work remains", step)
			if seen, ok := quietHotPtrs[resp.Pointer]; ok && !seen {
				quietHotPtrs[resp.Pointer] = true
				claimedQuietHot++
			}
			if seen, ok := quietColdPtrs[resp.Pointer]; ok && !seen {
				quietColdPtrs[resp.Pointer] = true
				claimedQuietCold++
			}
			for _, it := range resp.Items {
				_, aerr := qg.AckLeaseWire(ctx, partID, epoch, it.ItemIDHash, it.LeaseToken, "fair-worker", 0)
				require.NoError(t, aerr)
			}
		}

		vm := qg.MetricsSnapshot()
		require.Greater(t, vm.ReadyHubRotateProbesTotal, uint64(0), "rotating overflow probes must execute under saturation")
		require.Equal(t, quietHotCount, claimedQuietHot, "all overflowed quiet hot pointers must be admitted without starvation")
		require.Equal(t, quietColdCount, claimedQuietCold, "all newly-due cold pointers must be admitted without starvation")
		require.NoError(t, qg.ReadyHub().VerifyInvariants())
	})

	t.Run("NodeAsyncRotateProbePoolWiresQueueGroup", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		clk := sys.NewRealClock()
		coord := NewMemCoordinator(clk)
		t.Cleanup(func() { _ = coord.Close() })
		mt := NewMemTransport(clk)

		const (
			nodeID = "n-qv2-rot-probe"
			addr   = "n-qv2-rot-probe:9000"
		)
		tbl, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: nodeID, Addr: addr, AZ: "az-a", BootID: "boot-qv2-rot"},
			},
			RF:                  1,
			NumQueueShards:      1,
			QueuePartitionCount: 1,
		})
		require.NoError(t, err)
		qSID := tbl.QueueShardIDs[0]

		n, err := NewNode(NodeConfig{
			NodeID:                                nodeID,
			Addr:                                  addr,
			BootID:                                "boot-qv2-rot",
			Clock:                                 clk,
			Coordinator:                           coord,
			Transport:                             mt.Client(addr),
			WALFS:                                 sim.NewSimFS(sim.NewRand(7201)),
			ShardFSFactory:                        makeQueueSimShardFSFactory(7200),
			KeyTTL:                                time.Hour,
			QueueUseMemCold:                       true,
			QueueUseMemColdIndex:                  true,
			QueueReadyHubMaxEntries:               8,
			QueueReadyHubMaxEntriesPerScope:       4,
			QueueReadyHubMaxEntriesPerL1:          4,
			QueueReadyHubOverflowProbeInterval:    2,
			QueueReadyHubRotationDispatchInterval: 2,
			QueueLeaderInterval:                   time.Hour,
			QueueMaintInterval:                    time.Hour,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })
		mt.Register(addr, n.HandleRPC)

		require.NoError(t, n.ReconcileTable(ctx, tbl))
		rep := n.Replica(qSID)
		require.NotNil(t, rep)
		sent := rep.OnReportSent()
		rep.OnReportAck(sent, 5*time.Minute, clk.NowMS())
		require.True(t, rep.IsOpen())

		qg := n.QueueGroup(qSID)
		require.NotNil(t, qg)
		qg.OnBecamePrimary()

		pool := n.queueRotateProbe.Load()
		require.NotNil(t, pool)

		partID, epoch, ok := qg.PrimaryPartitionIDForGroup()
		require.True(t, ok)

		t0 := clk.NowMS() - 10_000
		noisyAcct := makeQueueV2Scope16(0xD101, 1)
		for i := range 30 {
			ptr := stqueue.PointerKey{
				Scope: stqueue.ScopePath{
					L1: noisyAcct,
					L4: makeQueueV2Scope16(0xD102, uint64(i+1)),
				},
				BucketVer: 1,
				BucketID:  1,
				KeyHash:   uint64(i + 1),
			}
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "async-noisy-%02d", i),
				GroupID: makeQueueV2Scope16(0xD103, uint64(i+1)),
				AtMS:    t0,
				Payload: []byte("noisy"),
			})
			require.NoError(t, err)
		}
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		require.True(t, qg.ReadyHub().IsOverflowed())

		quietPtr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{
				L1: makeQueueV2Scope16(0xD201, 1),
				L4: makeQueueV2Scope16(0xD202, 1),
			},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   999,
		}
		_, err = qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: quietPtr,
			ItemID:  []byte("async-quiet-1"),
			GroupID: makeQueueV2Scope16(0xD203, 1),
			AtMS:    t0 + 500,
			Payload: []byte("quiet"),
		})
		require.NoError(t, err)
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

		claimedQuiet := false
		for step := 0; step < 30 && !claimedQuiet; step++ {
			resp, cerr := qg.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
				ClientID:   "async-worker",
				MaxItems:   1,
				LeaseTTLMS: 10_000,
			})
			require.NoError(t, cerr)
			require.NotEmpty(t, resp.Items)
			if resp.Pointer == quietPtr {
				claimedQuiet = true
			}
			for _, it := range resp.Items {
				_, aerr := qg.AckLeaseWire(ctx, partID, epoch, it.ItemIDHash, it.LeaseToken, "async-worker", 0)
				require.NoError(t, aerr)
			}
			if step == 2 {
				waitCondReal(t, 3*time.Second, "async QueueGroup rotate probe executed", func() bool {
					return pool.ExecutedCount() > 0 && qg.MetricsSnapshot().ReadyHubRotateProbesTotal > 0
				})
			}
		}

		require.Greater(t, pool.ExecutedCount(), uint64(0), "node rotate probe pool must run for QueueGroup")
		require.Greater(t, qg.MetricsSnapshot().ReadyHubRotateProbesTotal, uint64(0))
		require.True(t, claimedQuiet, "async rotating probe must admit overflowed quiet pointer")
		require.NoError(t, qg.ReadyHub().VerifyInvariants())
	})
}

func TestQueueGroupFairness_PromoteDueColdPointersDedupAndOverflow(t *testing.T) {
	t.Run("DeduplicatesBusyColdQueueAndPromotesAllSiblingsInOneTick", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)

		qg := openFairnessTestQueueGroup(t, clk, 7301, nil, false, partID)
		t0 := clk.NowMS()

		busyPtr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{
				L1: makeQueueV2Scope16(0xE101, 1),
				L4: makeQueueV2Scope16(0xE102, 1),
			},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   1,
		}
		// 50 distinct due timestamps on 1 busy cold queue.
		const busyRows = 50
		for i := range busyRows {
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: busyPtr,
				ItemID:  fmt.Appendf(nil, "busy-cold-%03d", i),
				GroupID: makeQueueV2Scope16(0xE103, uint64(i+1)),
				AtMS:    t0 + 100_000 + int64(i*10),
				Payload: []byte("busy-cold"),
			})
			require.NoError(t, err)
		}

		// 10 sibling cold queues with later due timestamps.
		const siblingCount = 10
		siblingPtrs := make(map[stqueue.PointerKey]bool, siblingCount)
		for i := range siblingCount {
			ptr := stqueue.PointerKey{
				Scope: stqueue.ScopePath{
					L1: makeQueueV2Scope16(0xE201, uint64(i+1)),
					L4: makeQueueV2Scope16(0xE202, uint64(i+1)),
				},
				BucketVer: 1,
				BucketID:  1,
				KeyHash:   uint64(100 + i),
			}
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "sib-cold-%02d", i),
				GroupID: makeQueueV2Scope16(0xE203, uint64(i+1)),
				AtMS:    t0 + 105_000 + int64(i*10),
				Payload: []byte("sib-cold"),
			})
			require.NoError(t, err)
			siblingPtrs[ptr] = false
		}
		_, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)

		// Clear ReadyHub so only PromoteDueColdPointers populates it.
		qg.ReadyHub().SyncReady(nil)

		clk.AdvanceWall(120 * time.Second)
		promoted, err := qg.PromoteDueColdPointers(ctx, clk.NowMS())
		require.NoError(t, err)
		require.Equal(t, 1+siblingCount, promoted, "must emit exactly 1 ReadyEvent for busy queue + 1 per sibling")
		require.Equal(t, 1+siblingCount, qg.ReadyHub().Len())

		// Verify all 10 sibling queues are immediately selectable from ReadyHub
		// without draining the busy queue's 50 items first.
		claimedSiblings := 0
		for range 120 {
			if claimedSiblings == siblingCount {
				break
			}
			resp, cerr := qg.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
				ClientID:   "dedup-worker",
				MaxItems:   10,
				LeaseTTLMS: 10_000,
			})
			require.NoError(t, cerr)
			require.NotEmpty(t, resp.Items)
			if seen, ok := siblingPtrs[resp.Pointer]; ok && !seen {
				siblingPtrs[resp.Pointer] = true
				claimedSiblings++
			}
			for _, it := range resp.Items {
				_, aerr := qg.AckLeaseWire(ctx, partID, epoch, it.ItemIDHash, it.LeaseToken, "dedup-worker", 0)
				require.NoError(t, aerr)
			}
		}
		require.Equal(t, siblingCount, claimedSiblings, "all sibling cold queues must be promoted and claimed")
	})

	t.Run("SeedsIntoOverflowedReadyHubViaRotation", func(t *testing.T) {
		ctx := context.Background()
		clk := newOffsetWallClock()
		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)

		readyOpts := &queueengine.ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               8,
			MaxEntriesPerScope:       4,
			MaxEntriesPerL1:          8,
			OverflowProbeInterval:    100, // isolate PromoteDueColdPointers admission
			RotationDispatchInterval: 1,
		}
		qg := openFairnessTestQueueGroup(t, clk, 7311, readyOpts, false, partID)
		t0 := clk.NowMS()

		// Saturate ReadyHub with older hot pointers at t0.
		for i := range 20 {
			ptr := stqueue.PointerKey{
				Scope: stqueue.ScopePath{
					L1: makeQueueV2Scope16(0xE301, 1),
					L4: makeQueueV2Scope16(0xE302, uint64(i+1)),
				},
				BucketVer: 1,
				BucketID:  1,
				KeyHash:   uint64(i + 1),
			}
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "sat-hot-%02d", i),
				GroupID: makeQueueV2Scope16(0xE303, uint64(i+1)),
				AtMS:    t0,
				Payload: []byte("sat-hot"),
			})
			require.NoError(t, err)
		}
		require.True(t, qg.ReadyHub().IsOverflowed())

		coldPtr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{
				L1: makeQueueV2Scope16(0xE401, 1),
				L4: makeQueueV2Scope16(0xE402, 1),
			},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   777,
		}
		_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: coldPtr,
			ItemID:  []byte("overflow-cold-1"),
			GroupID: makeQueueV2Scope16(0xE403, 1),
			AtMS:    t0 + 100_000,
			Payload: []byte("overflow-cold"),
		})
		require.NoError(t, err)
		_, err = qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)

		clk.AdvanceWall(110 * time.Second)
		promoted, err := qg.PromoteDueColdPointers(ctx, clk.NowMS())
		require.NoError(t, err)
		require.Greater(t, promoted, 0, "PromoteDueColdPointers must rotate newly-due cold pointers into an overflowed hub")

		// Next claims must pick up the rotated cold pointer promptly.
		claimedCold := false
		for range 8 {
			resp, cerr := qg.ClaimWork(ctx, partID, epoch, stqueue.ClaimWorkReq{
				ClientID:   "ovf-cold-worker",
				MaxItems:   1,
				LeaseTTLMS: 10_000,
			})
			require.NoError(t, cerr)
			require.NotEmpty(t, resp.Items)
			if resp.Pointer == coldPtr {
				claimedCold = true
				break
			}
		}
		require.True(t, claimedCold, "promoted cold pointer must be dispatched from saturated ReadyHub")
		require.NoError(t, qg.ReadyHub().VerifyInvariants())
	})
}

func TestQueueGroupFairness_ScopedLatencySnapshotAndRealStats(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	clk := newOffsetWallClock()
	partA := partition.PartitionID(101)
	partB := partition.PartitionID(102)
	epoch := partition.OwnershipEpoch(1)

	qg := openFairnessTestQueueGroup(t, clk, 7401, nil, true, partA, partB)
	t0 := clk.NowMS()

	acct1 := makeQueueV2Scope16(0xF101, 1)
	acct2 := makeQueueV2Scope16(0xF201, 2)
	ptr1 := stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: acct1,
			L2: makeQueueV2Scope16(0xF102, 1),
			L3: makeQueueV2Scope16(0xF103, 1),
			L4: makeQueueV2Scope16(0xF104, 1),
		},
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   1,
	}
	ptr2 := stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: acct2,
			L2: makeQueueV2Scope16(0xF202, 2),
			L3: makeQueueV2Scope16(0xF203, 2),
			L4: makeQueueV2Scope16(0xF204, 2),
		},
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   2,
	}

	// Enqueue 2 items for acct1 on partA (one with FinalizeOnEmpty) and 3 items for acct2 on partB.
	for i := range 2 {
		_, err := qg.Enqueue(ctx, partA, epoch, stqueue.EnqueueReq{
			Pointer:         ptr1,
			ItemID:          fmt.Appendf(nil, "lat-a1-%d", i),
			GroupID:         makeQueueV2Scope16(0xF105, uint64(i+1)),
			AtMS:            t0,
			Payload:         []byte("payload-a1"),
			FinalizeOnEmpty: i == 0,
		})
		require.NoError(t, err)
	}
	for i := range 3 {
		_, err := qg.Enqueue(ctx, partB, epoch, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  fmt.Appendf(nil, "lat-a2-%d", i),
			GroupID: makeQueueV2Scope16(0xF205, uint64(i+1)),
			AtMS:    t0,
			Payload: []byte("payload-a2"),
		})
		require.NoError(t, err)
	}

	// Before deferred apply drains, OverlayBytes must reflect real staged bytes.
	require.Greater(t, qg.OverlayBytes(), int64(0), "expected non-zero OverlayBytes while deferred writes are queued")
	gsBeforeFlush := qg.GroupStats()
	require.Equal(t, qg.OverlayBytes(), gsBeforeFlush.OverlayBytes, "GroupStats.OverlayBytes must report real overlay bytes")

	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	// Advance clock by 50ms, claim + confirm + ack 1 item for acct1 (triggers FinalizeOnEmpty).
	clk.AdvanceWall(50 * time.Millisecond)
	cb1, err := qg.ClaimBatch(ctx, partA, epoch, queueengine.ClaimBatchReq{
		Pointer:     ptr1,
		MaxItems:    1,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "lat-w1",
	})
	require.NoError(t, err)
	require.Len(t, cb1.Items, 1)
	_, _, err = qg.ConfirmLeaseWire(ctx, partA, epoch, cb1.Items[0].ItemKey, cb1.Items[0].Token.Token, 10_000, "lat-w1")
	require.NoError(t, err)
	clk.AdvanceWall(100 * time.Millisecond)
	_, err = qg.AckLeaseWire(ctx, partA, epoch, cb1.Items[0].ItemKey, cb1.Items[0].Token.Token, "lat-w1", 0)
	require.NoError(t, err)

	// Advance clock further and claim + confirm + ack 2 items for acct2 on partB.
	clk.AdvanceWall(200 * time.Millisecond)
	cb2, err := qg.ClaimBatch(ctx, partB, epoch, queueengine.ClaimBatchReq{
		Pointer:     ptr2,
		MaxItems:    2,
		LeaseTTLMS:  10_000,
		Provisional: true,
		ClientID:    "lat-w2",
	})
	require.NoError(t, err)
	require.Len(t, cb2.Items, 2)
	for _, it := range cb2.Items {
		_, _, err = qg.ConfirmLeaseWire(ctx, partB, epoch, it.ItemKey, it.Token.Token, 10_000, "lat-w2")
		require.NoError(t, err)
	}
	clk.AdvanceWall(250 * time.Millisecond)
	for _, it := range cb2.Items {
		_, err = qg.AckLeaseWire(ctx, partB, epoch, it.ItemKey, it.Token.Token, "lat-w2", 0)
		require.NoError(t, err)
	}
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	// PendingFinalizeCount must be 1 in both Stats(partA) and GroupStats().
	partAStats, err := qg.Stats(ctx, partA, epoch)
	require.NoError(t, err)
	require.Equal(t, int64(1), partAStats.PendingFinalizeCount)
	require.Equal(t, qg.OverlayBytes(), partAStats.OverlayBytes)

	groupStats := qg.GroupStats()
	require.Equal(t, int64(1), groupStats.PendingFinalizeCount)
	require.Equal(t, qg.OverlayBytes(), groupStats.OverlayBytes)

	// Scoped QueueLatencySnapshot must isolate acct1 and acct2 samples.
	nowMS := clk.NowMS()
	lat1, err := qg.QueueLatencySnapshot(nowMS, stqueue.ScopePath{L1: acct1}, stqueue.ScopeLevelL1)
	require.NoError(t, err)
	lat2, err := qg.QueueLatencySnapshot(nowMS, stqueue.ScopePath{L1: acct2}, stqueue.ScopeLevelL1)
	require.NoError(t, err)
	latAll, err := qg.QueueLatencySnapshot(nowMS, stqueue.ScopePath{}, 0)
	require.NoError(t, err)

	require.Equal(t, uint64(1), lat1.SystemWait.Count, "acct1 must have exactly 1 claimed job sample")
	require.Equal(t, uint64(1), lat1.Execution.Count, "acct1 must have exactly 1 acked job execution sample")
	require.Equal(t, uint64(2), lat2.SystemWait.Count, "acct2 must have exactly 2 claimed job samples")
	require.Equal(t, uint64(2), lat2.Execution.Count, "acct2 must have exactly 2 acked job execution samples")
	require.Equal(t, lat1.SystemWait.Count+lat2.SystemWait.Count, latAll.SystemWait.Count)
	require.Equal(t, lat1.Execution.Count+lat2.Execution.Count, latAll.Execution.Count)
	require.Greater(t, lat1.OldestEligibleAgeMS, int64(0))
	require.Greater(t, lat2.OldestEligibleAgeMS, int64(0))
}

func TestQueueGroupFairness_SyncReadyHubWarmAndConcurrent(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()
	partID := defaultQueuePartitionIDForGroup(1)
	epoch := partition.OwnershipEpoch(1)

	readyOpts := &queueengine.ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               16,
		MaxEntriesPerScope:       8,
		MaxEntriesPerL1:          16,
		OverflowProbeInterval:    4,
		RotationDispatchInterval: 2,
	}
	qg := openFairnessTestQueueGroup(t, clk, 7501, readyOpts, false, partID)
	t0 := clk.NowMS()

	for i := range 32 {
		ptr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{
				L1: makeQueueV2Scope16(0x9101, uint64(i%4+1)),
				L4: makeQueueV2Scope16(0x9102, uint64(i+1)),
			},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   uint64(i + 1),
		}
		_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "sync-init-%02d", i),
			GroupID: makeQueueV2Scope16(0x9103, uint64(i+1)),
			AtMS:    t0 + int64(i),
			Payload: []byte("sync-payload"),
		})
		require.NoError(t, err)
	}
	require.Equal(t, 32, qg.QueueIDPointerCacheLen())

	// Run SyncReadyHub concurrently with live enqueues while ReadyHub is bounded.
	var (
		wg      sync.WaitGroup
		enqErrs atomic.Int64
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 20 {
			ptr := stqueue.PointerKey{
				Scope: stqueue.ScopePath{
					L1: makeQueueV2Scope16(0x9201, uint64(i%4+1)),
					L4: makeQueueV2Scope16(0x9202, uint64(i+1)),
				},
				BucketVer: 1,
				BucketID:  1,
				KeyHash:   uint64(1000 + i),
			}
			if _, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "sync-conc-%02d", i),
				GroupID: makeQueueV2Scope16(0x9203, uint64(i+1)),
				AtMS:    t0,
				Payload: []byte("sync-conc"),
			}); err != nil {
				enqErrs.Add(1)
			}
		}
	}()
	for range 3 {
		require.NoError(t, qg.SyncReadyHub(ctx))
	}
	wg.Wait()
	require.Zero(t, enqErrs.Load())
	require.True(t, qg.ReadyHub().IsOverflowed())
	require.NoError(t, qg.ReadyHub().VerifyInvariants())
}

func TestQueueGroupFairness_BoundedProbe10kAndPausedColdLookup(t *testing.T) {
	t.Run("SingleTenant10kPointersProbeIsBounded", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		clk := newOffsetWallClock()
		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)

		readyOpts := &queueengine.ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               64,
			MaxEntriesPerScope:       16,
			MaxEntriesPerL1:          64,
			OverflowProbeInterval:    8,
			RotationDispatchInterval: 2,
		}
		qg := openFairnessTestQueueGroup(t, clk, 7601, readyOpts, false, partID)
		t0 := clk.NowMS()

		// Batch-enqueue 10,000 distinct pointers under a single L1 tenant.
		const totalPtrs = 10_000
		const batchSize = 250
		singleAcct := makeQueueV2Scope16(0x6101, 1)
		singleFn := makeQueueV2Scope16(0x6102, 1)
		for base := 0; base < totalPtrs; base += batchSize {
			reqs := make([]stqueue.EnqueueReq, batchSize)
			for j := range batchSize {
				idx := base + j
				reqs[j] = stqueue.EnqueueReq{
					Pointer: stqueue.PointerKey{
						Scope:     stqueue.ScopePath{L1: singleAcct, L4: singleFn},
						BucketVer: 1,
						BucketID:  1,
						KeyHash:   uint64(idx + 1),
					},
					ItemID:  fmt.Appendf(nil, "scale-10k-%05d", idx),
					GroupID: makeQueueV2Scope16(0x6103, uint64(idx+1)),
					AtMS:    t0 + int64(idx),
					Payload: []byte("p"),
				}
			}
			_, err := qg.EnqueueBatch(ctx, partID, epoch, reqs)
			require.NoError(t, err)
		}
		require.True(t, qg.ReadyHub().IsOverflowed())

		part := qg.partition(partID)
		require.NotNil(t, part)

		// Direct ProbeReadyPointers must respect maxExamined/maxOut and advance nextStripe.
		evs, nextStripe, examined := part.qv2.ProbeReadyPointers(0, 128, 64)
		require.LessOrEqual(t, len(evs), 64)
		require.LessOrEqual(t, examined, 128)
		require.NotEmpty(t, evs)
		require.NotEqual(t, uint32(0), nextStripe, "bounded probe must stop early and advance stripe cursor")

		// Run 20 ProbeOverflowIntoHub passes on 10k single-tenant pointers and
		// verify each pass stays bounded (advancing the stripe cursor without full scans).
		start := time.Now()
		for range 20 {
			_ = qg.ProbeOverflowIntoHub(ctx, clk.NowMS(), 0, true)
		}
		elapsed := time.Since(start)
		require.Equal(t, uint64(20), qg.MetricsSnapshot().ReadyHubRotateProbesTotal)
		require.Less(t, elapsed/20, 25*time.Millisecond,
			"bounded single-tenant 10k ProbeOverflowIntoHub must stay O(bounded) (avg=%v)", elapsed/20)
		require.NoError(t, qg.ReadyHub().VerifyInvariants())
	})

	t.Run("PausedAndParkedColdPointersUseO1QIDLookupWithoutFullScan", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		clk := newOffsetWallClock()
		partID := defaultQueuePartitionIDForGroup(1)
		epoch := partition.OwnershipEpoch(1)

		qg := openFairnessTestQueueGroup(t, clk, 7611, nil, false, partID)
		t0 := clk.NowMS()

		// Populate 1,000 unrelated hot pointers so any accidental ReadyPointers
		// backfill would immediately inflate QueueIDPointerCacheLen to >= 1,000.
		for base := 0; base < 1000; base += 100 {
			reqs := make([]stqueue.EnqueueReq, 100)
			for j := range 100 {
				idx := base + j
				reqs[j] = stqueue.EnqueueReq{
					Pointer: stqueue.PointerKey{
						Scope:     stqueue.ScopePath{L1: makeQueueV2Scope16(0x6201, 1), L4: makeQueueV2Scope16(0x6202, 1)},
						BucketVer: 1,
						BucketID:  1,
						KeyHash:   uint64(idx + 1),
					},
					ItemID:  fmt.Appendf(nil, "bg-hot-%04d", idx),
					GroupID: makeQueueV2Scope16(0x6203, uint64(idx+1)),
					AtMS:    t0,
					Payload: []byte("hot"),
				}
			}
			_, err := qg.EnqueueBatch(ctx, partID, epoch, reqs)
			require.NoError(t, err)
		}

		pausedScope := makeQueueV2Scope16(0x6301, 1)
		require.NoError(t, qg.PauseScope(ctx, partID, epoch, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: pausedScope,
			Version: 1,
		}))
		pausedPtr := stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L1: makeQueueV2Scope16(0x6300, 1), L4: pausedScope},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   1,
		}
		parkedPtr := stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L1: makeQueueV2Scope16(0x6300, 2), L4: makeQueueV2Scope16(0x6302, 1)},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   2,
		}
		activePtr := stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L1: makeQueueV2Scope16(0x6300, 3), L4: makeQueueV2Scope16(0x6303, 1)},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   3,
		}
		for i, ptr := range []stqueue.PointerKey{pausedPtr, parkedPtr, activePtr} {
			_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "cold-target-%d", i),
				GroupID: makeQueueV2Scope16(0x6310, uint64(i+1)),
				AtMS:    t0 + 100_000 + int64(i*10),
				Payload: []byte("cold"),
			})
			require.NoError(t, err)
		}
		_, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)

		// Advance past the cold due time first, then park parkedPtr with an active
		// future WakeAtMS (ParkBucket clamps TTL to DefaultMaxParkTTLMS = 60s).
		clk.AdvanceWall(120 * time.Second)
		require.NoError(t, qg.ParkBucket(ctx, partID, epoch, stqueue.ParkBucketReq{
			Pointer: parkedPtr,
			TTLMS:   30_000,
		}))

		// Clear qidToPtr cache so PromoteDueColdPointers must resolve each cold
		// QueueID via O(1) LookupPointerByQueueID rather than scanning ReadyPointers.
		part := qg.partition(partID)
		require.NotNil(t, part)
		part.resetQueueIDPointerCache()
		require.Zero(t, qg.QueueIDPointerCacheLen())

		pausedQID, ok := part.qv2.LookupQueueID(pausedPtr)
		require.True(t, ok)
		gotPaused, ok := part.qv2.LookupPointerByQueueID(pausedQID)
		require.True(t, ok)
		require.Equal(t, pausedPtr, gotPaused)

		promoted, err := qg.PromoteDueColdPointers(ctx, clk.NowMS())
		require.NoError(t, err)
		require.Equal(t, 1, promoted, "only the 1 active cold pointer should be promoted")
		// Cache must only hold the 3 due cold pointers resolved in O(1), never all 1,000 hot pointers.
		require.Equal(t, 3, qg.QueueIDPointerCacheLen(),
			"PromoteDueColdPointers must resolve cold QIDs via O(1) lookup without ReadyPointers backfill")
	})
}

func TestQueueGroupFairness_SyncPartitionReadyBumpsNotifyGen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	clk := newOffsetWallClock()
	partA := partition.PartitionID(201)
	partB := partition.PartitionID(202)
	epoch := partition.OwnershipEpoch(1)

	qg := openFairnessTestQueueGroup(t, clk, 7701, nil, false, partA, partB)
	t0 := clk.NowMS()

	ptrA := stqueue.PointerKey{
		Scope:     stqueue.ScopePath{L1: makeQueueV2Scope16(0x7101, 1), L4: makeQueueV2Scope16(0x7102, 1)},
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   1,
	}
	ptrB := stqueue.PointerKey{
		Scope:     stqueue.ScopePath{L1: makeQueueV2Scope16(0x7201, 1), L4: makeQueueV2Scope16(0x7202, 1)},
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   2,
	}
	_, err := qg.Enqueue(ctx, partA, epoch, stqueue.EnqueueReq{
		Pointer: ptrA,
		ItemID:  []byte("sync-part-a"),
		GroupID: makeQueueV2Scope16(0x7103, 1),
		AtMS:    t0,
		Payload: []byte("a"),
	})
	require.NoError(t, err)
	_, err = qg.Enqueue(ctx, partB, epoch, stqueue.EnqueueReq{
		Pointer: ptrB,
		ItemID:  []byte("sync-part-b"),
		GroupID: makeQueueV2Scope16(0x7203, 1),
		AtMS:    t0,
		Payload: []byte("b"),
	})
	require.NoError(t, err)

	pB := qg.partition(partB)
	require.NotNil(t, pB)
	qg.ReadyHub().SyncReady(nil)

	genBefore := qg.readyNotifyGen.Load()
	qg.syncPartitionReadyIntoHub(pB)
	require.Greater(t, qg.readyNotifyGen.Load(), genBefore,
		"syncPartitionReadyIntoHub must bump readyNotifyGen before pushing to ReadyHub")
	require.Equal(t, 1, qg.ReadyHub().Len())

	// Concurrent SyncReadyHub and syncPartitionReadyIntoHub on a non-overflowed
	// hub must preserve both partitions' ready pointers without dropping any.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 10 {
			qg.syncPartitionReadyIntoHub(pB)
		}
	}()
	for range 10 {
		require.NoError(t, qg.SyncReadyHub(ctx))
	}
	wg.Wait()
	require.Equal(t, 2, qg.ReadyHub().Len())
	require.NoError(t, qg.ReadyHub().VerifyInvariants())
}

func TestQueueGroupFairness_ScopeLatencyWildcardAncestors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	clk := newOffsetWallClock()
	partID := defaultQueuePartitionIDForGroup(1)
	epoch := partition.OwnershipEpoch(1)

	qg := openFairnessTestQueueGroup(t, clk, 7801, nil, false, partID)
	t0 := clk.NowMS()

	acct1 := makeQueueV2Scope16(0x8101, 1)
	env1 := makeQueueV2Scope16(0x8102, 1)
	env2 := makeQueueV2Scope16(0x8102, 2)
	app1 := makeQueueV2Scope16(0x8103, 1)
	app2 := makeQueueV2Scope16(0x8103, 2)
	fn1 := makeQueueV2Scope16(0x8104, 1)
	fn2 := makeQueueV2Scope16(0x8104, 2)
	fn3 := makeQueueV2Scope16(0x8104, 3)

	ptr1 := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: acct1, L2: env1, L3: app1, L4: fn1}, BucketVer: 1, BucketID: 1, KeyHash: 1}
	ptr2 := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: acct1, L2: env2, L3: app1, L4: fn2}, BucketVer: 1, BucketID: 1, KeyHash: 2}
	ptr3 := stqueue.PointerKey{Scope: stqueue.ScopePath{L1: acct1, L2: env1, L3: app2, L4: fn3}, BucketVer: 1, BucketID: 1, KeyHash: 3}

	for i, ptr := range []stqueue.PointerKey{ptr1, ptr2, ptr3} {
		_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "wild-%d", i),
			GroupID: makeQueueV2Scope16(0x8110, uint64(i+1)),
			AtMS:    t0,
			Payload: []byte("w"),
		})
		require.NoError(t, err)
	}
	clk.AdvanceWall(40 * time.Millisecond)
	for i, ptr := range []stqueue.PointerKey{ptr1, ptr2, ptr3} {
		cb, err := qg.ClaimBatch(ctx, partID, epoch, queueengine.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			LeaseTTLMS:  10_000,
			Provisional: true,
			ClientID:    fmt.Sprintf("wild-w-%d", i),
		})
		require.NoError(t, err)
		require.Len(t, cb.Items, 1)
		_, _, err = qg.ConfirmLeaseWire(ctx, partID, epoch, cb.Items[0].ItemKey, cb.Items[0].Token.Token, 10_000, fmt.Sprintf("wild-w-%d", i))
		require.NoError(t, err)
		clk.AdvanceWall(10 * time.Millisecond)
		_, err = qg.AckLeaseWire(ctx, partID, epoch, cb.Items[0].ItemKey, cb.Items[0].Token.Token, fmt.Sprintf("wild-w-%d", i), 0)
		require.NoError(t, err)
	}

	nowMS := clk.NowMS()
	// L3 query with zero L2 wildcard (matching Node.TenantQueueLatency) must match
	// both env1 and env2 pointers under app1 while excluding app2.
	latApp1, err := qg.QueueLatencySnapshot(nowMS, stqueue.ScopePath{L1: acct1, L3: app1}, stqueue.ScopeLevelL3)
	require.NoError(t, err)
	require.Equal(t, uint64(2), latApp1.SystemWait.Count)
	require.Equal(t, uint64(2), latApp1.Execution.Count)

	// L4 query with matching L1/L3 and zero L2 wildcard must match ptr1.
	latFn1App1, err := qg.QueueLatencySnapshot(nowMS, stqueue.ScopePath{L1: acct1, L3: app1, L4: fn1}, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, uint64(1), latFn1App1.SystemWait.Count)
	require.Equal(t, uint64(1), latFn1App1.Execution.Count)

	// L4 query with mismatched non-zero L3 ancestor must exclude ptr1.
	latFn1WrongApp, err := qg.QueueLatencySnapshot(nowMS, stqueue.ScopePath{L1: acct1, L3: app2, L4: fn1}, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, uint64(0), latFn1WrongApp.SystemWait.Count)

	// L4 query with zero ancestors must match ptr1.
	latFn1Any, err := qg.QueueLatencySnapshot(nowMS, stqueue.ScopePath{L4: fn1}, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, uint64(1), latFn1Any.SystemWait.Count)
}

func TestQueueGroupFairness_RotateProbeColdCursorIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	clk := newOffsetWallClock()
	partID := defaultQueuePartitionIDForGroup(1)
	epoch := partition.OwnershipEpoch(1)

	qg := openFairnessTestQueueGroup(t, clk, 7901, nil, false, partID)
	t0 := clk.NowMS()

	// Enqueue 80 distinct cold pointers across 80 distinct L1 tenants (> 64 cold
	// rotate-probe limit so ProbeOverflowIntoHub leaves a saved cursor).
	for i := range 80 {
		ptr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{
				L1: makeQueueV2Scope16(0x8901, uint64(i+1)),
				L4: makeQueueV2Scope16(0x8902, uint64(i+1)),
			},
			BucketVer: 1,
			BucketID:  1,
			KeyHash:   uint64(i + 1),
		}
		_, err := qg.Enqueue(ctx, partID, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "iso-cold-%03d", i),
			GroupID: makeQueueV2Scope16(0x8903, uint64(i+1)),
			AtMS:    t0 + 100_000 + int64(i*10),
			Payload: []byte("iso"),
		})
		require.NoError(t, err)
	}
	_, err := qg.FlushColdPendingSST(ctx)
	require.NoError(t, err)

	clk.AdvanceWall(120 * time.Second)
	part := qg.partition(partID)
	require.NotNil(t, part)

	// ProbeOverflowIntoHub must advance its own cursor without touching
	// PromoteDueColdPointers's p.coldPromoteHasCursor.
	_ = qg.ProbeOverflowIntoHub(ctx, clk.NowMS(), 0, true)
	part.qidPtrMu.RLock()
	promoteHasCur := part.coldPromoteHasCursor
	part.qidPtrMu.RUnlock()
	require.False(t, promoteHasCur, "ProbeOverflowIntoHub must not mutate PromoteDueColdPointers cursor")

	rotCur := part.loadRotateProbeCursor()
	require.True(t, rotCur.coldHasCursor, "ProbeOverflowIntoHub must persist its own cold cursor")

	// Closing the group must reset the per-partition rotate-probe cursor fields.
	require.NoError(t, qg.Close())
	require.False(t, part.loadRotateProbeCursor().coldHasCursor, "closing QueueGroup must reset rotate-probe cursor")
}
