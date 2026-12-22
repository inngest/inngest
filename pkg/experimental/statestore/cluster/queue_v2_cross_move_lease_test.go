package cluster_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	queueclient "github.com/inngest/inngest/pkg/experimental/statestore/clients/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type qv2MoveOffsetClock struct {
	base     sys.Clock
	offsetMS atomic.Int64
}

func newQV2MoveOffsetClock() *qv2MoveOffsetClock {
	return &qv2MoveOffsetClock{base: sys.NewRealClock()}
}

func (c *qv2MoveOffsetClock) AdvanceWall(d time.Duration) {
	c.offsetMS.Add(d.Milliseconds())
}

func (c *qv2MoveOffsetClock) Now() time.Time {
	return c.base.Now().Add(time.Duration(c.offsetMS.Load()) * time.Millisecond)
}

func (c *qv2MoveOffsetClock) NowMS() int64 {
	return c.base.NowMS() + c.offsetMS.Load()
}

func (c *qv2MoveOffsetClock) MonoNow() time.Duration {
	return c.base.MonoNow()
}

func (c *qv2MoveOffsetClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	return c.base.AfterFunc(d, fn)
}

type qv2MovePinAuditTransport struct {
	cluster.PartitionMoveTransport
	onReadChunk func(groupID uint32, req cluster.PartSnapReadReq, resp cluster.PartSnapReadResp)
}

func (s *qv2MovePinAuditTransport) ReadSnapshotChunk(ctx context.Context, groupID uint32, req cluster.PartSnapReadReq) (cluster.PartSnapReadResp, error) {
	resp, err := s.PartitionMoveTransport.ReadSnapshotChunk(ctx, groupID, req)
	if err == nil && s.onReadChunk != nil {
		s.onReadChunk(groupID, req, resp)
	}
	return resp, err
}

func qv2MoveScope16(salt, idx uint64) [16]byte {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], salt)
	binary.LittleEndian.PutUint64(b[8:16], idx)
	return b
}

func qv2MovePointer(groupScope [16]byte, bucketID, keyHash uint64) stqueue.PointerKey {
	return stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: qv2MoveScope16(0x1101, 1),
			L2: qv2MoveScope16(0x1102, 1),
			L3: qv2MoveScope16(0x1103, 1),
			L4: groupScope,
		},
		BucketID: bucketID,
		KeyHash:  keyHash,
	}
}

func qv2MovePayload(tag byte, idx uint64) []byte {
	b := make([]byte, 1536)
	b[0] = tag
	binary.LittleEndian.PutUint64(b[1:9], idx)
	for i := 9; i < len(b); i++ {
		b[i] = byte((uint64(tag)*19 + idx*13 + uint64(i)) % 251)
	}
	return b
}

func qv2MoveFindScopeForPartition(t *testing.T, tbl *cluster.Table, wantPID partition.PartitionID, seed uint64) [16]byte {
	t.Helper()
	for i := uint64(1); i < 200_000; i++ {
		cand := qv2MoveScope16(seed, i)
		if row, _, ok := tbl.RouteQueueGroupPartition(cand); ok && row.PartitionID == wantPID {
			return cand
		}
	}
	t.Fatalf("could not find queue scope for partition %d", wantPID)
	return [16]byte{}
}

// TestQueueV2ClusterLiveMoveWithActiveLeasesAndGC executes an end-to-end live
// Queue v2 partition move (G1 -> G2) on a multi-group RF3 cluster using real
// Pebble, real coldlog, real cluster.Client, and clients/queue.ClusterClient.
// It seeds hot + direct-to-cold 1.5 KiB payloads, holds both confirmed and
// provisional leases across the move, runs concurrent Enqueue/Claim/Ack workers
// and aggressive RunColdGC on source G1 throughout the move, and verifies:
//   - Concurrent writers survive FreezePartition via FrozenRetryBudget.
//   - Pre-move confirmed leases complete on G2 via 16-byte LogicalLeaseToken
//     routing and PartitionMovedError redirect (ExtendLease, AckLease, Requeue,
//     CommitLease, AckLeaseBatch), while volatile provisional leases fail closed
//     and remain re-claimable on G2.
//   - Source movePin protects segments during concurrent RunColdGC until move
//     completion, then G1 reclaims/recycles its segments to 0 after ReclaimPartition.
//   - Drained 0-partition G1 handles Cancel*/Park*/Wake*/Scavenge cleanly.
func TestQueueV2ClusterLiveMoveWithActiveLeasesAndGC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	clk := newQV2MoveOffsetClock()
	const (
		numNodes       = 3
		numQueueShards = 2
		queuePartCount = 2
		rf             = 3
	)
	leaseTTL := 800 * time.Millisecond
	maxDrift := 50 * time.Millisecond

	var (
		handlerMu sync.RWMutex
		handlers  = make(map[string]cluster.Handler, numNodes)
		addrs     = make(map[string]string, numNodes)
		trs       = make(map[string]*tcp.Transport, numNodes)
	)
	nodeIDs := []string{"qv2m-n1", "qv2m-n2", "qv2m-n3"}
	azs := []string{"az-a", "az-b", "az-c"}
	for _, id := range nodeIDs {
		tr := tcp.New(tcp.Config{ControlStreamsPerNode: 2, BulkStreamsPerNode: 2})
		nid := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nid]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err)
		addrs[id] = addr
		trs[id] = tr
		t.Cleanup(func() { _ = tr.Close() })
	}

	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "qv2m-coord",
		LeaderAddr: "qv2m-coord",
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})
	t.Cleanup(func() { _ = coord.Close() })

	initNodes := make([]cluster.NodeRow, numNodes)
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}
	_, err := coord.Propose(ctx, cluster.Command{
		Type:                cluster.CmdInit,
		Nodes:               initNodes,
		RF:                  rf,
		NumQueueShards:      numQueueShards,
		QueuePartitionCount: queuePartCount,
		LeaseTTLMS:          leaseTTL.Milliseconds(),
		MaxDriftMS:          maxDrift.Milliseconds(),
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:        clk,
		LeaseTTL:     leaseTTL,
		MaxDrift:     maxDrift,
		StepInterval: 50 * time.Millisecond,
	})

	nodes := make(map[string]*cluster.Node, numNodes)
	for i, id := range nodeIDs {
		nd, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:                      id,
			Addr:                        addrs[id],
			AZ:                          azs[i],
			BootID:                      id + "-boot-1",
			DataDir:                     t.TempDir(),
			Clock:                       clk,
			Coordinator:                 coord,
			Controller:                  ctrl,
			Transport:                   trs[id],
			ReportInterval:              60 * time.Millisecond,
			KeyTTL:                      24 * time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebblePoolDBs:             2,
			QueueV2:                     true,
			QueuePebblePoolDBs:          2,
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueUseMemColdIndex:        false,
			QueueDirectColdLeadMS:       60_000,
			QueueColdLogSegmentBytes:    32 << 10,
			QueueColdLogSealIdleAge:     20 * time.Millisecond,
			QueueLeaderInterval:         35 * time.Millisecond,
			QueueMaintInterval:          time.Hour,
			KVCommitPersistInterval:     20 * time.Millisecond,
			KVCommitPersistMinInterval:  5 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxOverflowBytes(8 << 20),
				engine.WithMaxRuns(64),
			},
		})
		require.NoError(t, err)
		nodes[id] = nd
		handlerMu.Lock()
		handlers[id] = nd.HandleRPC
		handlerMu.Unlock()
		require.NoError(t, nd.Start(ctx))
		t.Cleanup(func() {
			handlerMu.Lock()
			delete(handlers, id)
			handlerMu.Unlock()
			_ = nd.Close()
		})
	}

	health := cluster.NewControllerPartitionHealth(ctrl)
	require.Eventually(t, func() bool {
		for _, id := range nodeIDs {
			_, _ = nodes[id].SendReport(ctx)
		}
		tbl := coord.Table()
		if tbl == nil || len(tbl.QueueShardIDs) != 2 {
			return false
		}
		for _, sid := range tbl.QueueShardIDs {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term || len(sr.InSync) != rf {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
				return false
			}
			qg := nodes[sr.Primary].QueueGroup(sid)
			if qg == nil || qg.IsFenced() || qg.Role() != queuev2.RolePrimary {
				return false
			}
		}
		return health.IsGroupHealthyTarget(tbl, tbl.QueueShardIDs[0]) &&
			health.IsGroupHealthyTarget(tbl, tbl.QueueShardIDs[1])
	}, 15*time.Second, 50*time.Millisecond)

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	clientTr := tcp.New(tcp.Config{ControlStreamsPerNode: 4, BulkStreamsPerNode: 2})
	t.Cleanup(func() { _ = clientTr.Close() })

	// Configure modest MaxRetries alongside a real FrozenRetryBudget so concurrent
	// writers survive the FreezePartition window via FrozenRetryBudget rather than
	// burning regular retries.
	rawClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:         clientTr,
		Seeds:             seeds,
		Clock:             clk,
		MaxRetries:        6,
		RetryBackoff:      15 * time.Millisecond,
		FrozenRetryBudget: 15 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawClient.Close() })
	qc := queueclient.NewCluster(rawClient)

	// Stale client pinned to pre-move table V1 to prove PartitionMovedError redirect
	// + LogicalLeaseToken routing after the move.
	staleRaw, err := cluster.NewClient(cluster.ClientConfig{
		Transport:         clientTr,
		Seeds:             seeds,
		Clock:             clk,
		MaxRetries:        6,
		RetryBackoff:      15 * time.Millisecond,
		FrozenRetryBudget: 15 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = staleRaw.Close() })
	staleQC := queueclient.NewCluster(staleRaw)
	preTbl, err := staleRaw.RefreshTable(ctx)
	require.NoError(t, err)

	g1, g2 := preTbl.QueueShardIDs[0], preTbl.QueueShardIDs[1]
	g1Parts := preTbl.PartitionsForGroup(g1)
	g2Parts := preTbl.PartitionsForGroup(g2)
	require.Len(t, g1Parts, 1)
	require.Len(t, g2Parts, 1)
	partID := g1Parts[0].PartitionID
	dstPartID := g2Parts[0].PartitionID

	srcScope := qv2MoveFindScopeForPartition(t, preTbl, partID, 0xA701)
	dstScope := qv2MoveFindScopeForPartition(t, preTbl, dstPartID, 0xA702)

	ptrLeases := qv2MovePointer(srcScope, 1, 101)
	ptrProv := qv2MovePointer(srcScope, 2, 202)
	ptrCold := qv2MovePointer(srcScope, 3, 303)
	ptrColdLeased := qv2MovePointer(srcScope, 4, 404)
	ptrConcurrent := qv2MovePointer(srcScope, 5, 505)
	ptrRequeueDst := qv2MovePointer(srcScope, 6, 606)
	ptrZeroCheck := qv2MovePointer(srcScope, 7, 707)
	ptrDstNative := qv2MovePointer(dstScope, 1, 801)

	grpMain := qv2MoveScope16(0xB101, 1)
	grpCancel := qv2MoveScope16(0xB102, 1)
	nowMS := clk.NowMS()

	// 1. Seed hot items for pre-move confirmed leases (ExtendLease+AckLease,
	// Requeue, CommitLease, AckLeaseBatch x2) and pre-move provisional leases.
	for i := range 5 {
		_, err := qc.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrLeases,
			ItemID:  fmt.Appendf(nil, "pre-lease-hot-%d", i),
			GroupID: grpMain,
			AtMS:    nowMS + int64(i),
			Payload: qv2MovePayload('L', uint64(i)),
		})
		require.NoError(t, err)
	}
	provPayload := qv2MovePayload('P', 1)
	provEnq, err := qc.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrProv,
		ItemID:  []byte("pre-lease-provisional-0"),
		GroupID: grpMain,
		AtMS:    nowMS,
		Payload: provPayload,
	})
	require.NoError(t, err)

	// Seed multi-segment sealed direct-to-cold items (36 x 1.5 KiB > 54 KiB > 32 KiB
	// segment size) plus 2 cold items that will be promoted and confirmed pre-move.
	coldAtMS := nowMS + 180_000
	expectedCold := make(map[stqueue.ItemKey][]byte, 36)
	coldBatch := make([]stqueue.EnqueueReq, 36)
	for i := range coldBatch {
		payload := qv2MovePayload('C', uint64(i))
		coldBatch[i] = stqueue.EnqueueReq{
			Pointer: ptrCold,
			ItemID:  fmt.Appendf(nil, "pre-move-cold-%03d", i),
			GroupID: grpMain,
			AtMS:    coldAtMS + int64(i),
			Payload: payload,
		}
	}
	coldRes, err := rawClient.QueueEnqueueBatch(ctx, coldBatch)
	require.NoError(t, err)
	for i, r := range coldRes {
		require.NoError(t, r.Err)
		expectedCold[r.Resp.ItemIDHash] = coldBatch[i].Payload
	}

	coldLeaseAtMS := nowMS + 80_000
	for i := range 2 {
		_, err := qc.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrColdLeased,
			ItemID:  fmt.Appendf(nil, "pre-move-cold-leased-%d", i),
			GroupID: grpMain,
			AtMS:    coldLeaseAtMS + int64(i),
			Payload: qv2MovePayload('D', uint64(i)),
		})
		require.NoError(t, err)
	}

	// Materialize sealed coldlog segments on all 3 G1 replicas before starting GC.
	g1Pri := preTbl.Shards[g1].Primary
	g1SeedLSN := nodes[g1Pri].QueueGroup(g1).CommittedLSN()
	require.Eventually(t, func() bool {
		for _, nid := range nodeIDs {
			qg := nodes[nid].QueueGroup(g1)
			if qg == nil || qg.AppliedLSN() < g1SeedLSN {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond)
	for _, nid := range nodeIDs {
		qg := nodes[nid].QueueGroup(g1)
		require.NoError(t, qg.Partition(partID).ColdStore().FlushSpillBuffers(ctx))
		_, err := qg.FlushColdPendingSST(ctx)
		require.NoError(t, err)
		sealed, err := qg.SealIdleOlderThan(0)
		require.NoError(t, err)
		require.GreaterOrEqual(t, sealed, 1)
		vm := qg.V2MetricsSnapshot()
		require.GreaterOrEqual(t, vm.ColdLogSealedSegments, int64(2),
			"source node %s must hold multi-segment sealed coldlog before move", nid)
	}

	// Seed one native item on G2 and confirm its lease for mixed-partition AckLeaseBatch.
	_, err = qc.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrDstNative,
		ItemID:  []byte("dst-native-lease-item"),
		GroupID: grpMain,
		AtMS:    nowMS,
		Payload: qv2MovePayload('N', 1),
	})
	require.NoError(t, err)
	cbNative, err := qc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrDstNative,
		MaxItems:    1,
		LeaseTTLMS:  120_000,
		Provisional: true,
		ClientID:    "native-w",
	})
	require.NoError(t, err)
	require.Len(t, cbNative.Items, 1)
	nativeLease := cbNative.Items[0]
	_, err = qc.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   nativeLease.ItemIDHash,
		LeaseToken:   nativeLease.LeaseToken,
		LogicalToken: nativeLease.LogicalToken,
		LeaseTTLMS:   120_000,
		ClientID:     "native-w",
	})
	require.NoError(t, err)

	// 2. Claim and confirm the 5 hot leases + 2 cold leases (after advancing clock
	// past coldLeaseAtMS) AND claim 1 provisional lease before the move.
	cbHot, err := qc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrLeases,
		MaxItems:    5,
		LeaseTTLMS:  120_000,
		Provisional: true,
		ClientID:    "pre-move-w",
	})
	require.NoError(t, err)
	require.Len(t, cbHot.Items, 5)
	confItems := make([]stqueue.ConfirmLeaseReq, len(cbHot.Items))
	for i, it := range cbHot.Items {
		require.True(t, it.LogicalToken.IsValid())
		require.Equal(t, partID, it.LogicalToken.PartitionID)
		confItems[i] = stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   120_000,
			ClientID:     "pre-move-w",
		}
	}
	confResp, err := qc.ConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confItems})
	require.NoError(t, err)
	for i, r := range confResp.Results {
		require.NoError(t, r.Err, "pre-move hot confirm %d", i)
	}

	clk.AdvanceWall(85 * time.Second)
	cbColdLease, err := qc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrColdLeased,
		MaxItems:    2,
		LeaseTTLMS:  120_000,
		Provisional: true,
		ClientID:    "pre-move-cold-w",
	})
	require.NoError(t, err)
	require.Len(t, cbColdLease.Items, 2)
	for i, it := range cbColdLease.Items {
		require.True(t, it.LogicalToken.IsValid())
		_, err := qc.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   120_000,
			ClientID:     "pre-move-cold-w",
		})
		require.NoError(t, err, "pre-move cold confirm %d", i)
	}

	cbProv, err := qc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrProv,
		MaxItems:    1,
		LeaseTTLMS:  120_000,
		Provisional: true,
		ClientID:    "pre-move-prov-w",
	})
	require.NoError(t, err)
	require.Len(t, cbProv.Items, 1)
	provItem := cbProv.Items[0]
	require.True(t, provItem.Provisional)
	require.True(t, provItem.LogicalToken.IsValid())

	// 3. Start background concurrent Enqueue + Claim/Ack workers AND aggressive
	// RunColdGC on source G1 replicas throughout the live partition move.
	stopBG := make(chan struct{})
	var (
		bgWG          sync.WaitGroup
		bgErrMu       sync.Mutex
		bgErrs        []string
		enqCount      atomic.Int64
		ackCount      atomic.Int64
		gcTicks       atomic.Int64
		pinAudited    atomic.Bool
		enqKeysMu     sync.Mutex
		enqLiveKeys   = make(map[stqueue.ItemKey][]byte)
		ackedLiveKeys = make(map[stqueue.ItemKey]struct{})
	)
	recordBGErr := func(format string, args ...any) {
		bgErrMu.Lock()
		bgErrs = append(bgErrs, fmt.Sprintf(format, args...))
		bgErrMu.Unlock()
	}

	// Concurrent Enqueue worker: must survive FreezePartition via FrozenRetryBudget
	// with zero unexpected errors.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for seq := uint64(1); ; seq++ {
			select {
			case <-stopBG:
				return
			default:
			}
			payload := qv2MovePayload('W', seq)
			enq, eerr := qc.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptrConcurrent,
				ItemID:  fmt.Appendf(nil, "live-move-enq-%06d", seq),
				GroupID: grpMain,
				AtMS:    clk.NowMS(),
				Payload: payload,
			})
			if eerr != nil {
				recordBGErr("enqueue worker seq %d failed: %v", seq, eerr)
				return
			}
			enqKeysMu.Lock()
			enqLiveKeys[enq.ItemIDHash] = payload
			enqKeysMu.Unlock()
			enqCount.Add(1)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Concurrent Claim + Ack worker (non-provisional claim so every returned
	// replicated lease token survives the move boundary cleanly too).
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for {
			select {
			case <-stopBG:
				return
			default:
			}
			cb, cerr := qc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptrConcurrent,
				MaxItems:    4,
				LeaseTTLMS:  60_000,
				Provisional: false,
				ClientID:    "live-move-claimer",
			})
			if cerr != nil {
				recordBGErr("claim worker failed: %v", cerr)
				return
			}
			if len(cb.Items) == 0 {
				time.Sleep(3 * time.Millisecond)
				continue
			}
			for _, it := range cb.Items {
				if aerr := qc.AckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash:   it.ItemIDHash,
					LeaseToken:   it.LeaseToken,
					LogicalToken: it.LogicalToken,
					ClientID:     "live-move-claimer",
				}); aerr != nil {
					recordBGErr("ack worker failed: %v", aerr)
					return
				}
				enqKeysMu.Lock()
				ackedLiveKeys[it.ItemIDHash] = struct{}{}
				enqKeysMu.Unlock()
				ackCount.Add(1)
			}
		}
	}()

	// Aggressive RunColdGC on all 3 source G1 replicas during the move.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for {
			select {
			case <-stopBG:
				return
			default:
			}
			for _, nid := range nodeIDs {
				if qg := nodes[nid].QueueGroup(g1); qg != nil {
					_, _ = qg.RunColdGC(ctx, 0)
					gcTicks.Add(1)
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	require.Eventually(t, func() bool {
		return enqCount.Load() >= 10 && ackCount.Load() >= 5 && gcTicks.Load() >= 3
	}, 10*time.Second, 15*time.Millisecond)

	// 4. Execute full live partition migration G1 -> G2 via PartitionMoveOrchestrator,
	// auditing that source movePin protects coldlog segments while snapshot chunks
	// stream under aggressive RunColdGC.
	baseMoveClient := cluster.NewTransportPartitionMoveClient(coord.Table, clientTr)
	auditMoveClient := &qv2MovePinAuditTransport{
		PartitionMoveTransport: baseMoveClient,
		onReadChunk: func(groupID uint32, req cluster.PartSnapReadReq, resp cluster.PartSnapReadResp) {
			if groupID != g1 || req.CloseOnly {
				return
			}
			g1PriID := coord.Table().Shards[g1].Primary
			if qg := nodes[g1PriID].QueueGroup(g1); qg != nil {
				_, _ = qg.RunColdGC(ctx, 0)
				vm := qg.V2MetricsSnapshot()
				if vm.ColdLogDiskBytes > 0 && vm.ColdLogSealedSegments > 0 {
					pinAudited.Store(true)
				}
			}
		},
	}
	orch := cluster.NewPartitionMoveOrchestrator(coord, auditMoveClient, health, cluster.PartitionMoveConfig{
		SnapChunkBytes: 16 << 10,
		TailFetchBytes: 64 << 10,
	})

	rowBefore, ok := coord.Table().Partition(partID)
	require.True(t, ok)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:                   cluster.CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: rowBefore.OwnershipEpoch,
		TargetGroupID:          g2,
	})
	require.NoError(t, err)

	moveDone := false
	for step := range 256 {
		done, stepErr := orch.StepPartitionMove(ctx, uint64(step+1), coord.Table(), partID)
		if stepErr != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if done {
			moveDone = true
			break
		}
	}
	require.True(t, moveDone, "live partition move G1 -> G2 must complete")
	require.True(t, pinAudited.Load(), "source movePin must protect sealed coldlog segments during snapshot read under concurrent RunColdGC")

	finalTbl := coord.Table()
	rowAfter, ok := finalTbl.Partition(partID)
	require.True(t, ok)
	require.Equal(t, g2, rowAfter.OwnerGroupID)
	require.Equal(t, partition.OwnershipEpoch(2), rowAfter.OwnershipEpoch)
	require.True(t, rowAfter.OwnerActivated)
	require.Nil(t, rowAfter.Migration)
	require.Empty(t, finalTbl.PartitionsForGroup(g1))

	for _, nid := range nodeIDs {
		require.NoError(t, nodes[nid].ReconcileTable(ctx, finalTbl))
	}

	// Let concurrent writers run briefly on G2 post-move, then stop them.
	enqAtMove := enqCount.Load()
	require.Eventually(t, func() bool {
		return enqCount.Load() >= enqAtMove+10
	}, 10*time.Second, 20*time.Millisecond)
	close(stopBG)
	bgWG.Wait()

	bgErrMu.Lock()
	require.Empty(t, bgErrs, "concurrent workers must survive FreezePartition via FrozenRetryBudget with 0 errors: %v", bgErrs)
	bgErrMu.Unlock()

	// 5. Verify EVERY confirmed lease held BEFORE the move succeeds on G2 via
	// 16-byte LogicalLeaseToken routing and PartitionMovedError redirect!
	// (a) ExtendLease + AckLease via staleQC (still cached on pre-move G1 table!).
	expMS, err := staleQC.ExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    cbHot.Items[0].ItemIDHash,
		LeaseToken:    cbHot.Items[0].LeaseToken,
		LogicalToken:  cbHot.Items[0].LogicalToken,
		NewLeaseTTLMS: 180_000,
		ClientID:      "post-move-w",
	})
	require.NoError(t, err)
	require.Greater(t, expMS, clk.NowMS())
	require.GreaterOrEqual(t, staleRaw.Table().Version, finalTbl.Version,
		"stale client must refresh table via PartitionMovedError redirect")
	require.NoError(t, staleQC.AckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:   cbHot.Items[0].ItemIDHash,
		LeaseToken:   cbHot.Items[0].LeaseToken,
		LogicalToken: cbHot.Items[0].LogicalToken,
		ClientID:     "post-move-w",
	}))

	// (b) Requeue pre-move confirmed lease on G2 with replaced 1.5 KiB payload.
	reqPayload := qv2MovePayload('Q', 1)
	require.ErrorIs(t, qc.Requeue(ctx, stqueue.RequeueReq{
		ItemIDHash:     cbHot.Items[1].ItemIDHash,
		LeaseToken:     cbHot.Items[1].LeaseToken,
		LogicalToken:   cbHot.Items[1].LogicalToken,
		NewAtMS:        clk.NowMS(),
		NewPointer:     &ptrRequeueDst,
		Payload:        reqPayload,
		ReplacePayload: true,
		ClientID:       "post-move-w",
	}), stqueue.ErrInvalidArg)
	require.NoError(t, qc.Requeue(ctx, stqueue.RequeueReq{
		ItemIDHash:     cbHot.Items[1].ItemIDHash,
		LeaseToken:     cbHot.Items[1].LeaseToken,
		LogicalToken:   cbHot.Items[1].LogicalToken,
		NewAtMS:        clk.NowMS(),
		Payload:        reqPayload,
		ReplacePayload: true,
		ClientID:       "post-move-w",
	}))
	gotReq, err := qc.GetItem(ctx, stqueue.GetItemReq{ItemIDHash: cbHot.Items[1].ItemIDHash, Pointer: &cbHot.Items[1].Pointer})
	require.NoError(t, err)
	require.Equal(t, reqPayload, gotReq.Payload)

	// (c) CommitLease pre-move confirmed lease on G2 atomically enqueuing follow-up item.
	followPayload := qv2MovePayload('F', 1)
	commitRes, err := qc.CommitLease(ctx, stqueue.CommitLeaseReq{
		Ack: stqueue.AckLeaseReq{
			ItemIDHash:   cbHot.Items[2].ItemIDHash,
			LeaseToken:   cbHot.Items[2].LeaseToken,
			LogicalToken: cbHot.Items[2].LogicalToken,
			ClientID:     "post-move-w",
		},
		Next: []stqueue.EnqueueReq{{
			Pointer: ptrRequeueDst,
			ItemID:  []byte("post-move-commit-followup"),
			GroupID: grpMain,
			AtMS:    clk.NowMS(),
			Payload: followPayload,
		}},
	})
	require.NoError(t, err)
	require.Len(t, commitRes, 1)
	gotFollow, err := qc.GetItem(ctx, stqueue.GetItemReq{ItemIDHash: commitRes[0].ItemIDHash, Pointer: &ptrRequeueDst})
	require.NoError(t, err)
	require.Equal(t, followPayload, gotFollow.Payload)

	// (d) AckLeaseBatch spanning migrated hot leases, migrated cold confirmed
	// leases, AND G2's native partition lease in one batch!
	ackBatchResp, err := qc.AckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: cbHot.Items[3].ItemIDHash, LeaseToken: cbHot.Items[3].LeaseToken, LogicalToken: cbHot.Items[3].LogicalToken},
			{ItemIDHash: cbHot.Items[4].ItemIDHash, LeaseToken: cbHot.Items[4].LeaseToken, LogicalToken: cbHot.Items[4].LogicalToken},
			{ItemIDHash: cbColdLease.Items[0].ItemIDHash, LeaseToken: cbColdLease.Items[0].LeaseToken, LogicalToken: cbColdLease.Items[0].LogicalToken},
			{ItemIDHash: cbColdLease.Items[1].ItemIDHash, LeaseToken: cbColdLease.Items[1].LeaseToken, LogicalToken: cbColdLease.Items[1].LogicalToken},
			{ItemIDHash: nativeLease.ItemIDHash, LeaseToken: nativeLease.LeaseToken, LogicalToken: nativeLease.LogicalToken},
		},
	})
	require.NoError(t, err)
	require.Len(t, ackBatchResp.Results, 5)
	for i, r := range ackBatchResp.Results {
		require.NoError(t, r.Err, "post-move AckLeaseBatch[%d]", i)
	}

	// (e) Pre-move volatile provisional lease must fail closed with ErrInvalidLease
	// on G2, and the item must remain cleanly claimable with intact 1.5 KiB payload.
	_, provErr := qc.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   provItem.ItemIDHash,
		LeaseToken:   provItem.LeaseToken,
		LogicalToken: provItem.LogicalToken,
		LeaseTTLMS:   30_000,
		ClientID:     "pre-move-prov-w",
	})
	require.ErrorIs(t, provErr, stqueue.ErrInvalidLease)
	cbProvAfter, err := qc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrProv,
		MaxItems:    1,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "post-move-prov-reclaim",
	})
	require.NoError(t, err)
	require.Len(t, cbProvAfter.Items, 1)
	require.Equal(t, provEnq.ItemIDHash, cbProvAfter.Items[0].ItemIDHash)
	require.Equal(t, provPayload, cbProvAfter.Items[0].Payload)
	_, err = qc.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   cbProvAfter.Items[0].ItemIDHash,
		LeaseToken:   cbProvAfter.Items[0].LeaseToken,
		LogicalToken: cbProvAfter.Items[0].LogicalToken,
		LeaseTTLMS:   30_000,
		ClientID:     "post-move-prov-reclaim",
	})
	require.NoError(t, err)
	require.NoError(t, qc.AckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:   cbProvAfter.Items[0].ItemIDHash,
		LeaseToken:   cbProvAfter.Items[0].LeaseToken,
		LogicalToken: cbProvAfter.Items[0].LogicalToken,
		ClientID:     "post-move-prov-reclaim",
	}))

	// 6. Verify all 36 migrated cold items drain from G2 with exact 1.5 KiB payloads.
	clk.AdvanceWall(120 * time.Second)
	drainedCold := make(map[stqueue.ItemKey][]byte, len(expectedCold))
	deadline := time.Now().Add(20 * time.Second)
	for len(drainedCold) < len(expectedCold) && time.Now().Before(deadline) {
		cb, cerr := qc.ClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptrCold,
			MaxItems:    16,
			LeaseTTLMS:  15_000,
			Provisional: true,
			ClientID:    "cold-dst-drain",
		})
		require.NoError(t, cerr)
		if len(cb.Items) == 0 {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		for _, it := range cb.Items {
			want, ok := expectedCold[it.ItemIDHash]
			require.True(t, ok, "unexpected cold item %x", it.ItemIDHash)
			require.True(t, bytes.Equal(want, it.Payload), "cold item %x 1.5 KiB payload mismatch", it.ItemIDHash)
			_, err := qc.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash:   it.ItemIDHash,
				LeaseToken:   it.LeaseToken,
				LogicalToken: it.LogicalToken,
				LeaseTTLMS:   15_000,
				ClientID:     "cold-dst-drain",
			})
			require.NoError(t, err)
			require.NoError(t, qc.AckLease(ctx, stqueue.AckLeaseReq{
				ItemIDHash:   it.ItemIDHash,
				LeaseToken:   it.LeaseToken,
				LogicalToken: it.LogicalToken,
				ClientID:     "cold-dst-drain",
			}))
			drainedCold[it.ItemIDHash] = bytes.Clone(it.Payload)
		}
	}
	require.Len(t, drainedCold, len(expectedCold), "all 36 migrated cold items must drain cleanly from G2")

	// 7. Verify source G1 releases movePin and reclaims/recycles its segments to 0
	// across ALL 3 G1 replicas after ReclaimPartition.
	g1PriAfter := finalTbl.Shards[g1].Primary
	g1ReclaimLSN := nodes[g1PriAfter].QueueGroup(g1).CommittedLSN()
	require.Eventually(t, func() bool {
		for _, nid := range nodeIDs {
			qg := nodes[nid].QueueGroup(g1)
			if qg == nil || qg.AppliedLSN() < g1ReclaimLSN || qg.HasPendingApply() {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond)

	for _, nid := range nodeIDs {
		qg := nodes[nid].QueueGroup(g1)
		require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
		_, err := qg.RunColdGC(ctx, 0)
		require.NoError(t, err)
		vm := qg.V2MetricsSnapshot()
		require.Equal(t, uint64(0), vm.ColdLogDiskBytes, "source G1 replica %s must reclaim coldlog bytes to 0", nid)
		require.Equal(t, int64(0), vm.ColdLogSealedSegments, "source G1 replica %s must have 0 sealed segments", nid)
		require.Equal(t, uint64(0), vm.ColdLogLiveBytes, "source G1 replica %s must have 0 live bytes", nid)
		require.Equal(t, uint64(0), vm.ColdLogGarbageBytes, "source G1 replica %s must have 0 garbage bytes", nid)
	}

	// 8. Verify drained 0-partition G1 handles Cancel*/Park*/Wake*/Scavenge cleanly
	// (both cluster-wide fan-out hitting 0-partition G1 and redirected RPCs to G2).
	zEnq, err := qc.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrZeroCheck,
		ItemID:  []byte("zero-part-check-item"),
		GroupID: grpCancel,
		AtMS:    clk.NowMS(),
		Payload: qv2MovePayload('Z', 1),
	})
	require.NoError(t, err)
	require.NoError(t, qc.ParkBucket(ctx, stqueue.ParkBucketReq{Pointer: ptrZeroCheck, TTLMS: 30_000}))
	require.NoError(t, qc.WakeGroup(ctx, stqueue.WakeGroupReq{GroupScope: srcScope, Pointer: &ptrZeroCheck}))
	require.NoError(t, qc.CancelItem(ctx, stqueue.CancelItemReq{Pointer: ptrZeroCheck, ItemIDHash: zEnq.ItemIDHash, GroupID: grpCancel}))
	require.NoError(t, qc.CancelPointer(ctx, ptrZeroCheck))
	require.NoError(t, qc.CancelGroup(ctx, stqueue.CancelGroupReq{GroupID: grpCancel}))
	require.NoError(t, qc.BulkCancel(ctx, stqueue.BulkCancelReq{GroupScope: srcScope, StartMS: 0, EndMS: clk.NowMS() + 1_000}))
	_, err = qc.Scavenge(ctx, stqueue.ScavengeReq{MaxItems: 64})
	require.NoError(t, err)

	// Direct wire RPCs targeting 0-partition G1 primary (fan-out / unscoped CancelGroup,
	// BulkCancel, Scavenge) must return nil wire error cleanly with zero panics.
	g1PriNode := nodes[finalTbl.Shards[g1].Primary]
	g1Hdr := cluster.ClientHeader{
		ShardID:      g1,
		Epoch:        finalTbl.Shards[g1].Epoch,
		TableVersion: finalTbl.Version,
	}
	cgBytes, err := cluster.EncodeQueueCancelGroupReq(cluster.QueueCancelGroupReq{
		Header: g1Hdr,
		Req:    stqueue.CancelGroupReq{GroupID: grpCancel},
	})
	require.NoError(t, err)
	_, cgRespBytes, err := g1PriNode.HandleRPC(ctx, cluster.MsgQueueCancelGroup, cgBytes)
	require.NoError(t, err)
	cgResp, err := cluster.DecodeQueueCancelGroupResp(cgRespBytes)
	require.NoError(t, err)
	require.NoError(t, cluster.DecodeWireError(cgResp.Err))

	bcBytes, err := cluster.EncodeQueueBulkCancelReq(cluster.QueueBulkCancelReq{
		Header: g1Hdr,
		Req:    stqueue.BulkCancelReq{StartMS: 0, EndMS: clk.NowMS()},
	})
	require.NoError(t, err)
	_, bcRespBytes, err := g1PriNode.HandleRPC(ctx, cluster.MsgQueueBulkCancel, bcBytes)
	require.NoError(t, err)
	bcResp, err := cluster.DecodeQueueBulkCancelResp(bcRespBytes)
	require.NoError(t, err)
	require.NoError(t, cluster.DecodeWireError(bcResp.Err))

	scavBytes, err := cluster.EncodeQueueScavengeReq(cluster.QueueScavengeReq{
		Header: g1Hdr,
		Req:    stqueue.ScavengeReq{MaxItems: 32},
	})
	require.NoError(t, err)
	_, scavRespBytes, err := g1PriNode.HandleRPC(ctx, cluster.MsgQueueScavenge, scavBytes)
	require.NoError(t, err)
	scavResp, err := cluster.DecodeQueueScavengeResp(scavRespBytes)
	require.NoError(t, err)
	require.NoError(t, cluster.DecodeWireError(scavResp.Err))

	// Direct scoped ParkBucket / WakeGroup / CancelPointer / CancelItem against
	// 0-partition G1 for the migrated scope must return *PartitionMovedError.
	pbBytes, err := cluster.EncodeQueueParkBucketReq(cluster.QueueParkBucketReq{
		Header: g1Hdr,
		Req:    stqueue.ParkBucketReq{Pointer: ptrZeroCheck, TTLMS: 5_000},
	})
	require.NoError(t, err)
	_, pbRespBytes, err := g1PriNode.HandleRPC(ctx, cluster.MsgQueueParkBucket, pbBytes)
	require.NoError(t, err)
	pbResp, err := cluster.DecodeQueueParkBucketResp(pbRespBytes)
	require.NoError(t, err)
	var movedErr *cluster.PartitionMovedError
	require.True(t, errors.As(cluster.DecodeWireError(pbResp.Err), &movedErr),
		"scoped ParkBucket hitting 0-partition G1 must return PartitionMovedError")
	require.Equal(t, g2, movedErr.OwnerGroupID)

	// Verify destination followers maintained 0 cold payload reads and 0 exact-index probes.
	g2Pri := finalTbl.Shards[g2].Primary
	for _, nid := range nodeIDs {
		if nid == g2Pri {
			continue
		}
		qg := nodes[nid].QueueGroup(g2)
		require.Zero(t, qg.FollowerColdPayloadReads(), "G2 follower %s must have 0 cold payload reads", nid)
		require.Zero(t, qg.FollowerExactIndexProbes(), "G2 follower %s must have 0 exact-index probes", nid)
	}
}
