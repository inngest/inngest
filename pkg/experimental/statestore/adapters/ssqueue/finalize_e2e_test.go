package ssqueue_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/util"
	"github.com/inngest/inngest/pkg/util/errs"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// newSSQueueFinalizeProdCluster launches a 3-node TCP cluster with production
// queue mount options: RF=2, NumKVShards=1, NumQueueShards=2, DeferApply=true
// (cluster.NewNode default), bounded ArenaMaxBytes, real PebbleColdIndex
// (QueueUseMemColdIndex=false), and real ODirectFIFOWheelStore
// (QueueUseMemCold=false).
func newSSQueueFinalizeProdCluster(t *testing.T, arenaMaxBytes int64) *ssqueueTCPCluster {
	t.Helper()

	const (
		numNodes       = 3
		numKVShards    = 1
		numQueueShards = 2
		rf             = 2
	)

	clk := sys.NewRealClock()
	leaseTTL := 600 * time.Millisecond
	maxDrift := 50 * time.Millisecond
	reportInterval := 75 * time.Millisecond

	nodeIDs := make([]string, numNodes)
	azs := []string{"az-a", "az-b", "az-c"}
	addrs := make(map[string]string, numNodes)
	transports := make(map[string]*tcp.Transport, numNodes)
	var handlerMu sync.RWMutex
	handlers := make(map[string]cluster.Handler, numNodes)

	for i := range numNodes {
		id := fmt.Sprintf("sqf%d", i+1)
		nodeIDs[i] = id
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		require.NoError(t, err, "tcp listen %s", id)
		transports[id] = tr
		addrs[id] = addr
	}

	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   nodeIDs[0],
		LeaderAddr: addrs[nodeIDs[0]],
		LeaseTTL:   leaseTTL,
		MaxDrift:   maxDrift,
	})

	initNodes := make([]cluster.NodeRow, numNodes)
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i%len(azs)],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdInit,
		Nodes:          initNodes,
		RF:             rf,
		NumKVShards:    numKVShards,
		NumQueueShards: numQueueShards,
		LeaseTTLMS:     leaseTTL.Milliseconds(),
		MaxDriftMS:     maxDrift.Milliseconds(),
	})
	if err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	nodes := make(map[string]*cluster.Node, numNodes)
	for i, id := range nodeIDs {
		dir := t.TempDir()
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:                      id,
			Addr:                        addrs[id],
			AZ:                          azs[i%len(azs)],
			BootID:                      id + "-boot-1",
			DataDir:                     dir,
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   transports[id],
			ReportInterval:              reportInterval,
			KeyTTL:                      24 * time.Hour,
			ClaimTTL:                    24 * time.Hour,
			KVCacheBytes:                64 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             4 << 20,
			KVPebblePoolDBs:             2,
			QueueUseMemCold:             false, // real ODirectFIFOWheelStore
			QueueUseMemColdIndex:        false, // real PebbleColdIndex
			QueueColdIndexMemTableBytes: 4 << 20,
			QueueTableOpts: func(_ uint32) queueengine.TableOptions {
				return queueengine.TableOptions{
					OverlayBytes:  4 << 20,
					ArenaMaxBytes: arenaMaxBytes,
				}
			},
			QueueLeaderInterval:        50 * time.Millisecond,
			QueueMaintInterval:         250 * time.Millisecond,
			KVCommitPersistInterval:    25 * time.Millisecond,
			KVCommitPersistMinInterval: 5 * time.Millisecond,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxOverflowBytes(8 << 20),
				engine.WithMaxRuns(64),
			},
		})
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	waitClusterCond(t, 15*time.Second, "all KV and Queue shard primaries open and synced", func() bool {
		tbl := coord.Table()
		if len(tbl.KVShardIDs) != numKVShards || len(tbl.QueueShardIDs) != numQueueShards {
			return false
		}
		allShards := append(append([]uint32(nil), tbl.KVShardIDs...), tbl.QueueShardIDs...)
		for _, sid := range allShards {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := nodes[sr.Primary].Replica(sid)
			if rep == nil || !rep.IsOpen() || rep.Mode() != cluster.ModePrimary {
				return false
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sid) == nil {
					return false
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					return false
				}
			}
		}
		return true
	})

	for _, id := range nodeIDs {
		_, err := nodes[id].SendReport(ctx)
		require.NoError(t, err, "initial SendReport %s", id)
	}

	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		seeds[i] = addrs[id]
	}
	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    clientTr,
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   12,
		RetryBackoff: 15 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	tc := &ssqueueTCPCluster{
		t:           t,
		clk:         clk,
		coord:       coord,
		nodes:       nodes,
		nodeOrder:   nodeIDs,
		addrs:       addrs,
		transports:  transports,
		handlerMu:   &handlerMu,
		handlers:    handlers,
		clientTr:    clientTr,
		client:      client,
		ctx:         ctx,
		cancel:      cancel,
		closedNodes: make(map[string]bool),
	}
	t.Cleanup(tc.close)
	return tc
}

// manualSemaphorePool enforces a function-level manual-release semaphore cap
// and records every CapacityManager.Release call (including ForceReleaseSemaphores).
type manualSemaphorePool struct {
	mu           sync.Mutex
	capacity     int
	retryAfter   time.Duration
	holders      map[ulid.ULID]struct{}
	leaseToRun   map[ulid.ULID]ulid.ULID
	peakInUse    int
	releaseCalls []constraintapi.CapacityReleaseRequest
}

func newManualSemaphorePool(capacity int, retryAfter time.Duration) *manualSemaphorePool {
	return &manualSemaphorePool{
		capacity:   capacity,
		retryAfter: retryAfter,
		holders:    make(map[ulid.ULID]struct{}),
		leaseToRun: make(map[ulid.ULID]ulid.ULID),
	}
}

func (p *manualSemaphorePool) Check(context.Context, *constraintapi.CapacityCheckRequest) (*constraintapi.CapacityCheckResponse, errs.UserError, errs.InternalError) {
	return &constraintapi.CapacityCheckResponse{}, nil, nil
}

func (p *manualSemaphorePool) Acquire(_ context.Context, req *constraintapi.CapacityAcquireRequest) (*constraintapi.CapacityAcquireResponse, errs.InternalError) {
	p.mu.Lock()
	defer p.mu.Unlock()

	runID := req.LeaseRunIDs[req.IdempotencyKey]
	hasManual := false
	var semConstraint *constraintapi.SemaphoreConstraint
	for _, c := range req.Constraints {
		if c.Kind == constraintapi.ConstraintKindSemaphore && c.Semaphore != nil && c.Semaphore.Release == constraintapi.SemaphoreReleaseManual {
			hasManual = true
			semConstraint = c.Semaphore
			break
		}
	}

	if hasManual {
		if _, already := p.holders[runID]; !already {
			if len(p.holders) >= p.capacity {
				return &constraintapi.CapacityAcquireResponse{
					RetryAfter: req.CurrentTime.Add(p.retryAfter),
					ExhaustedConstraints: []constraintapi.ConstraintItem{
						{
							Kind:      constraintapi.ConstraintKindSemaphore,
							Semaphore: semConstraint,
						},
					},
				}, nil
			}
			p.holders[runID] = struct{}{}
			if len(p.holders) > p.peakInUse {
				p.peakInUse = len(p.holders)
			}
		}
	}

	lid, err := ulid.New(ulid.Timestamp(req.CurrentTime.Add(req.Duration)), rand.Reader)
	if err != nil {
		return nil, errs.Wrap(0, false, "ulid error: %w", err)
	}
	if hasManual {
		p.leaseToRun[lid] = runID
	}
	return &constraintapi.CapacityAcquireResponse{
		Leases: []constraintapi.CapacityLease{
			{LeaseID: lid, IdempotencyKey: req.IdempotencyKey},
		},
	}, nil
}

func (p *manualSemaphorePool) ExtendLease(_ context.Context, req *constraintapi.CapacityExtendLeaseRequest) (*constraintapi.CapacityExtendLeaseResponse, errs.InternalError) {
	lid, err := ulid.New(ulid.Timestamp(time.Now().Add(req.Duration)), rand.Reader)
	if err != nil {
		return nil, errs.Wrap(0, false, "ulid error: %w", err)
	}
	p.mu.Lock()
	if runID, ok := p.leaseToRun[req.LeaseID]; ok {
		delete(p.leaseToRun, req.LeaseID)
		p.leaseToRun[lid] = runID
	}
	p.mu.Unlock()
	return &constraintapi.CapacityExtendLeaseResponse{LeaseID: &lid}, nil
}

func (p *manualSemaphorePool) Release(_ context.Context, req *constraintapi.CapacityReleaseRequest) (*constraintapi.CapacityReleaseResponse, errs.InternalError) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if req != nil {
		p.releaseCalls = append(p.releaseCalls, *req)
		if runID, ok := p.leaseToRun[req.LeaseID]; ok {
			delete(p.leaseToRun, req.LeaseID)
			if req.ForceReleaseSemaphores {
				delete(p.holders, runID)
			}
		}
	}
	return &constraintapi.CapacityReleaseResponse{}, nil
}

// ReleaseManual idempotently releases runID's manual semaphore slot.
func (p *manualSemaphorePool) ReleaseManual(runID ulid.ULID) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.holders[runID]; !ok {
		return false
	}
	delete(p.holders, runID)
	return true
}

func (p *manualSemaphorePool) InUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.holders)
}

func (p *manualSemaphorePool) PeakInUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peakInUse
}

func (p *manualSemaphorePool) ReleaseCalls() []constraintapi.CapacityReleaseRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]constraintapi.CapacityReleaseRequest, len(p.releaseCalls))
	copy(out, p.releaseCalls)
	return out
}

// -----------------------------------------------------------------------------
// Unit tests: codec, shard ops, InspectTrackedRun, pause/migration immunity,
// and ConfirmLease ambiguity handling (Section 5.1)
// -----------------------------------------------------------------------------

func TestSSQueueFinalize_CodecAndShardOps(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC))

	shard, err := ssqueue.NewEmbedded("", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	var inspector queue.QueueRunInspector = shard

	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	runID := ulid.MustNew(ulid.Timestamp(clk.Now()), rand.Reader)

	startData := makeItem(acctID, envID, fnID, runID, "start-job", queue.KindStart)
	startData.Identifier.AppID = appID
	startQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "start-job",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        startData,
	}, clk.Now(), queue.EnqueueOpts{FinalizeOnEmpty: true})
	require.NoError(t, err)

	// queued Start must NOT be tracked before lease confirm.
	st, err := inspector.InspectTrackedRun(ctx, scope, runID)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
	require.False(t, st.Tracked)
	require.Zero(t, st.NormalJobs)
	require.False(t, st.Finalizing)

	// Lease (which confirms) tracks the run with NormalJobs=1.
	lid, err := shard.Lease(ctx, startQI, 10*time.Second, clk.Now())
	require.NoError(t, err)
	startQI.LeaseID = lid

	st, err = inspector.InspectTrackedRun(ctx, scope, runID)
	require.NoError(t, err)
	require.True(t, st.Tracked)
	require.Equal(t, uint32(1), st.NormalJobs)
	require.False(t, st.Finalizing)

	// ack Start -> NormalJobs=0, Finalizing=true, F auto-enqueued.
	require.NoError(t, shard.Dequeue(ctx, startQI, queue.DequeueMatchItemLease()))
	st, err = inspector.InspectTrackedRun(ctx, scope, runID)
	require.NoError(t, err)
	require.True(t, st.Tracked)
	require.Zero(t, st.NormalJobs)
	require.True(t, st.Finalizing)

	// DecodeStoredItem paths: ItemsByRunID, Peek, LoadQueueItem, ItemExists, InspectItem, InspectRun.
	expectedFID := ssqueue.FinalizeJobID(runID)

	byRun, err := shard.ItemsByRunID(ctx, scope, runID)
	require.NoError(t, err)
	require.Len(t, byRun, 1)
	fStored := byRun[0]
	require.Equal(t, queue.KindFinalize, fStored.Data.Kind)
	require.Equal(t, expectedFID, fStored.ID)
	require.NotNil(t, fStored.Data.JobID)
	require.Equal(t, expectedFID, *fStored.Data.JobID)
	require.Equal(t, acctID, fStored.Data.Identifier.AccountID)
	require.Equal(t, envID, fStored.WorkspaceID)
	require.Equal(t, envID, fStored.Data.Identifier.WorkspaceID)
	require.Equal(t, appID, fStored.Data.Identifier.AppID)
	require.Equal(t, fnID, fStored.FunctionID)
	require.Equal(t, fnID, fStored.Data.Identifier.WorkflowID)
	require.Equal(t, runID, fStored.Data.Identifier.RunID)
	require.Nil(t, fStored.LeaseID)

	peeked, err := shard.Peek(ctx, &queue.QueuePartition{
		ID:         fnID.String(),
		AccountID:  acctID,
		EnvID:      &envID,
		FunctionID: &fnID,
	}, clk.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, peeked, 1)
	require.Equal(t, queue.KindFinalize, peeked[0].Data.Kind)
	require.Equal(t, expectedFID, peeked[0].ID)

	loaded, err := shard.LoadQueueItem(ctx, expectedFID)
	require.NoError(t, err)
	require.Equal(t, queue.KindFinalize, loaded.Data.Kind)
	require.Equal(t, runID, loaded.Data.Identifier.RunID)

	exists, err := shard.ItemExists(ctx, scope, expectedFID)
	require.NoError(t, err)
	require.True(t, exists)

	itemInsp, err := shard.InspectItem(ctx, ssqueue.InspectItemReq{JobID: expectedFID})
	require.NoError(t, err)
	require.Equal(t, expectedFID, itemInsp.JobID)
	require.NotNil(t, itemInsp.Item)
	require.Equal(t, queue.KindFinalize, itemInsp.Item.Data.Kind)

	runInsp, err := shard.InspectRun(ctx, runID)
	require.NoError(t, err)
	require.Len(t, runInsp.Items, 1)
	require.Equal(t, expectedFID, runInsp.Items[0].JobID)
	require.NotNil(t, runInsp.Items[0].Item)
	require.Equal(t, queue.KindFinalize, runInsp.Items[0].Item.Data.Kind)

	// claim F via ClaimWork and verify DecodeClaimedItem + Requeue (payload stays empty!) + ExtendLease + Dequeue.
	cw, err := shard.Client().ClaimWork(ctx, ssqueue.ClaimWorkReq{
		MaxItems:   4,
		LeaseTTLMS: 5_000,
		Timeout:    time.Second,
	})
	require.NoError(t, err)
	require.True(t, stqueue.IsFinalizePointer(cw.Pointer))
	require.Len(t, cw.Items, 1)
	require.Empty(t, cw.Items[0].Payload)

	fClaimed, err := ssqueue.DecodeClaimedItem(cw.Items[0])
	require.NoError(t, err)
	require.Equal(t, queue.KindFinalize, fClaimed.Data.Kind)
	require.Equal(t, expectedFID, fClaimed.ID)
	require.Equal(t, acctID, fClaimed.Data.Identifier.AccountID)
	require.Equal(t, envID, fClaimed.Data.Identifier.WorkspaceID)
	require.Equal(t, appID, fClaimed.Data.Identifier.AppID)
	require.Equal(t, fnID, fClaimed.Data.Identifier.WorkflowID)
	require.Equal(t, runID, fClaimed.Data.Identifier.RunID)
	require.NotNil(t, fClaimed.LeaseID)

	// Requeue F with incremented attempt: must succeed and preserve empty payload in arena!
	fClaimed.Data.Attempt = 1
	retryAt := clk.Now().Add(time.Second)
	require.NoError(t, shard.Requeue(ctx, fClaimed, retryAt))

	rawF, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: stqueue.FinalizeItemKey([16]byte(runID)),
		GroupScope: [16]byte(fnID),
	})
	require.NoError(t, err)
	require.Empty(t, rawF.Payload, "requeued F must remain payload-free")
	require.Equal(t, uint32(1), rawF.Attempt)

	// Advance clock, re-lease F, extend lease, and dequeue -> run untracked!
	clk.Advance(2 * time.Second)
	_, err = shard.PromoteDue(ctx)
	require.NoError(t, err)

	fLid, err := shard.Lease(ctx, *loaded, 10*time.Second, clk.Now())
	require.NoError(t, err)
	fExtLid, err := shard.ExtendLease(ctx, *loaded, *fLid, 20*time.Second)
	require.NoError(t, err)
	loaded.LeaseID = fExtLid
	require.NoError(t, shard.Dequeue(ctx, *loaded, queue.DequeueMatchItemLease()))

	st, err = inspector.InspectTrackedRun(ctx, scope, runID)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
	require.False(t, st.Tracked)
	require.Zero(t, st.NormalJobs)
	require.False(t, st.Finalizing)
}

func TestSSQueueFinalize_InspectTrackedRunRoutingHint(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC))
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	lb, err := ssqueue.NewLocalBackend(ctx, "", ssqueue.WithClock(clk), ssqueue.WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lb.Close() })

	var observedScopes [][16]byte
	spy := &inspectRunSpyClient{
		QueueClient: lb,
		inspectRunFn: func(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error) {
			observedScopes = append(observedScopes, scopeL4)
			return lb.InspectRun(ctx, scopeL4, groupID)
		},
	}

	// default shard passes scope.FunctionID as L4 hint (O(1) single-shard read).
	shDefault, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shDefault.Close()) })

	_, err = shDefault.InspectTrackedRun(ctx, scope, ulid.Make())
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
	require.Equal(t, [][16]byte{[16]byte(fnID)}, observedScopes)

	// Shard with custom WithBucketFunc passes zero L4 so cluster.Client fans out safely.
	observedScopes = nil
	shCustom, err := ssqueue.NewCluster(spy, ssqueue.NewMemKV(clk),
		ssqueue.WithClock(clk),
		ssqueue.WithBucketFunc(func(_ context.Context, _ queue.QueueItem, def ssqueue.BucketKey) ssqueue.BucketKey {
			return def
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shCustom.Close()) })

	_, err = shCustom.InspectTrackedRun(ctx, scope, ulid.Make())
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
	var zero [16]byte
	require.Equal(t, [][16]byte{zero}, observedScopes)
}

type inspectRunSpyClient struct {
	ssqueue.QueueClient
	inspectRunFn func(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error)
}

func (s *inspectRunSpyClient) InspectRun(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error) {
	if s.inspectRunFn != nil {
		return s.inspectRunFn(ctx, scopeL4, groupID)
	}
	return s.QueueClient.InspectRun(ctx, scopeL4, groupID)
}

func TestSSQueueFinalize_ScannerPauseAndMigrationImmunity(t *testing.T) {
	ctx := context.Background()
	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(50*time.Millisecond),
		ssqueue.WithQueueOptions(
			queue.WithPartitionPausedGetter(func(_ context.Context, id uuid.UUID) queue.PartitionPausedInfo {
				return queue.PartitionPausedInfo{Paused: id == fnID}
			}),
		),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	// Enqueue & confirm & ack Start to produce F, then enqueue a normal job on fnID.
	runID := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
	startData := makeItem(acctID, envID, fnID, runID, "mig-start", queue.KindStart)
	startData.Identifier.AppID = appID
	startQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "mig-start",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        startData,
	}, time.Now(), queue.EnqueueOpts{FinalizeOnEmpty: true})
	require.NoError(t, err)
	lid, err := shard.Lease(ctx, startQI, 5*time.Second, time.Now())
	require.NoError(t, err)
	startQI.LeaseID = lid
	require.NoError(t, shard.Dequeue(ctx, startQI, queue.DequeueMatchItemLease()))

	// Enqueue a normal job on the same function that MUST stay blocked.
	otherRun := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "blocked-normal",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        makeItem(acctID, envID, fnID, otherRun, "blocked-normal", queue.KindEdge),
	}, time.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	// pause both L4 and L1 AND install an active function migration lock!
	require.NoError(t, shard.PauseScope(ctx, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL4, ScopeID: fnID}))
	require.NoError(t, shard.PauseScope(ctx, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL1, ScopeID: acctID}))
	lockUntil := time.Now().Add(time.Minute)
	require.NoError(t, shard.SetFunctionMigrate(ctx, scope, &lockUntil))

	scanCtx, scanCancel := context.WithCancel(ctx)
	defer scanCancel()

	sem := util.NewTrackingSemaphore(4)
	gotFinalize := make(chan queue.QueueItem, 1)
	var normalDispatched atomic.Int32

	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			defer sem.Release(1)
			if item.I.Data.Kind == queue.KindFinalize {
				require.NoError(t, shard.Dequeue(ctx, item.I))
				select {
				case gotFinalize <- item.I:
				default:
				}
			} else {
				normalDispatched.Add(1)
			}
			var zero queue.DispatchedItem
			return zero, nil
		},
	}

	scanDone := make(chan error, 1)
	go func() { scanDone <- shard.Run(scanCtx, rt) }()

	select {
	case fQI := <-gotFinalize:
		require.Equal(t, queue.KindFinalize, fQI.Data.Kind)
		require.Equal(t, runID, fQI.Data.Identifier.RunID)
		require.Equal(t, appID, fQI.Data.Identifier.AppID)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for KindFinalize under L4+L1 pause, PartitionPausedGetter, and migration lock")
	}

	// give the scanner a brief window to prove normal jobs remain blocked.
	time.Sleep(100 * time.Millisecond)
	scanCancel()
	require.NoError(t, <-scanDone)
	require.Zero(t, normalDispatched.Load(), "normal jobs must remain blocked while paused and migration-locked")
}

func TestSSQueueFinalize_ScannerConfirmLeaseAmbiguity(t *testing.T) {
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

	makeFinalizeStartItem := func(runID ulid.ULID, jobID string) queue.QueueItem {
		it := makeItem(acctID, envID, fnID, runID, jobID, queue.KindStart)
		it.Semaphores = []constraintapi.Semaphore{
			{
				ID:      constraintapi.SemaphoreIDFn(fnID),
				Weight:  1,
				Release: constraintapi.SemaphoreReleaseManual,
			},
		}
		return queue.QueueItem{
			ID:          jobID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        it,
		}
	}

	t.Run("ambiguous_committed_recovers_and_dispatches", func(t *testing.T) {
		ctx := context.Background()
		runID := ulid.Make()
		qi := makeFinalizeStartItem(runID, "ambig-committed")
		payload, err := ssqueue.EncodeQueueItem(qi)
		require.NoError(t, err)
		ptr, _ := ssqueue.PointerKeyForItem(qi)
		itemHash := ssqueue.ItemIDHash(qi.ID)
		const leaseTok uint64 = (1 << 44) | 0x101
		confirmedExpiryMS := time.Now().Add(30 * time.Second).UnixMilli()

		var claimedOnce atomic.Bool
		var getItemCalls atomic.Int32
		var unclaimCalls atomic.Int32
		dispatchedCh := make(chan queue.ProcessItem, 1)

		fakeCli := &fakeClusterQueueClient{
			shardIDsFn: func() []uint32 { return []uint32{1} },
			claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
				if claimedOnce.CompareAndSwap(false, true) {
					return ssqueue.ClaimWorkResp{
						Pointer: ptr,
						Items: []stqueue.ClaimedItem{{
							Pointer:          ptr,
							ItemID:           []byte(qi.ID),
							ItemIDHash:       itemHash,
							GroupID:          [16]byte(runID),
							AtMS:             time.Now().UnixMilli(),
							Flags:            stqueue.ItemFlagFinalizeOnEmpty,
							Payload:          payload,
							LeaseToken:       leaseTok,
							LeaseExpiresAtMS: time.Now().Add(2 * time.Second).UnixMilli(),
							Provisional:      true,
						}},
					}, nil
				}
				<-ctx.Done()
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			},
			confirmLeaseFn: func(context.Context, stqueue.ConfirmLeaseReq) (int64, error) {
				// Raw transport timeout (NOT wrapped in ErrMutationOutcomeUnknown).
				return 0, context.DeadlineExceeded
			},
			unclaimAndParkFn: func(context.Context, stqueue.UnclaimAndParkReq) error {
				unclaimCalls.Add(1)
				return nil
			},
		}
		getItemWrapper := &confirmAmbiguityClient{
			fakeClusterQueueClient: fakeCli,
			getItemFn: func(_ context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
				getItemCalls.Add(1)
				require.Equal(t, itemHash, req.ItemIDHash)
				require.Equal(t, ptr.Scope.L4, req.GroupScope)
				// ConfirmLease DID commit on primary: !Provisional and matching LeaseToken.
				return stqueue.StoredItem{
					Pointer:          ptr,
					ItemIDHash:       itemHash,
					Provisional:      false,
					LeaseToken:       leaseTok,
					LeaseExpiresAtMS: confirmedExpiryMS,
					InProgress:       true,
				}, nil
			},
		}

		sh, err := ssqueue.NewCluster(getItemWrapper, ssqueue.NewMemKV(sys.NewRealClock()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		cm := newManualSemaphorePool(10, 50*time.Millisecond)
		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{}
			}),
		)

		scanCtx, scanCancel := context.WithCancel(ctx)
		defer scanCancel()
		sem := util.NewTrackingSemaphore(4)
		var dispatched atomic.Int32
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				dispatched.Add(1)
				select {
				case dispatchedCh <- item:
				default:
				}
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		scanDone := make(chan error, 1)
		go func() { scanDone <- sh.Run(scanCtx, rt) }()

		var gotItem queue.ProcessItem
		select {
		case gotItem = <-dispatchedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for recovered dispatch after committed ConfirmLease transport error")
		}
		scanCancel()
		require.NoError(t, <-scanDone)

		require.Equal(t, int32(1), dispatched.Load(), "committed ConfirmLease must recover and dispatch qi")
		require.Equal(t, int32(1), getItemCalls.Load(), "must inspect item via GetItem on transport error")
		require.Zero(t, unclaimCalls.Load(), "recovered committed lease must NOT be unclaimed")
		require.NotNil(t, gotItem.I.LeaseID)
		require.Equal(t, ssqueue.EncodeLeaseID(confirmedExpiryMS, ptr.Slot(), leaseTok), *gotItem.I.LeaseID)
		require.NotNil(t, gotItem.CapacityLease, "recovered dispatch must retain capLease")

		require.Empty(t, cm.ReleaseCalls(), "recovered dispatch must NOT prematurely release capLease")
		require.Equal(t, 1, cm.InUse(), "manual semaphore must remain held by dispatched worker")
	})

	t.Run("ambiguous_uncommitted_releases_manual_semaphore", func(t *testing.T) {
		ctx := context.Background()
		runID := ulid.Make()
		qi := makeFinalizeStartItem(runID, "ambig-uncommitted")
		payload, err := ssqueue.EncodeQueueItem(qi)
		require.NoError(t, err)
		ptr, _ := ssqueue.PointerKeyForItem(qi)
		itemHash := ssqueue.ItemIDHash(qi.ID)
		const leaseTok uint64 = (1 << 44) | 0x202

		var claimedOnce atomic.Bool
		var getItemCalls atomic.Int32
		doneCh := make(chan struct{})
		var doneOnce sync.Once

		fakeCli := &fakeClusterQueueClient{
			shardIDsFn: func() []uint32 { return []uint32{1} },
			claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
				if claimedOnce.CompareAndSwap(false, true) {
					return ssqueue.ClaimWorkResp{
						Pointer: ptr,
						Items: []stqueue.ClaimedItem{{
							Pointer:          ptr,
							ItemID:           []byte(qi.ID),
							ItemIDHash:       itemHash,
							GroupID:          [16]byte(runID),
							AtMS:             time.Now().UnixMilli(),
							Flags:            stqueue.ItemFlagFinalizeOnEmpty,
							Payload:          payload,
							LeaseToken:       leaseTok,
							LeaseExpiresAtMS: time.Now().Add(2 * time.Second).UnixMilli(),
							Provisional:      true,
						}},
					}, nil
				}
				<-ctx.Done()
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			},
			confirmLeaseFn: func(context.Context, stqueue.ConfirmLeaseReq) (int64, error) {
				return 0, context.DeadlineExceeded
			},
			unclaimAndParkFn: func(context.Context, stqueue.UnclaimAndParkReq) error {
				doneOnce.Do(func() { close(doneCh) })
				return nil
			},
		}
		getItemWrapper := &confirmAmbiguityClient{
			fakeClusterQueueClient: fakeCli,
			getItemFn: func(_ context.Context, _ stqueue.GetItemReq) (stqueue.StoredItem, error) {
				getItemCalls.Add(1)
				// ConfirmLease did NOT commit: item is still Provisional.
				return stqueue.StoredItem{
					Pointer:     ptr,
					ItemIDHash:  itemHash,
					Provisional: true,
					LeaseToken:  leaseTok,
					InProgress:  true,
				}, nil
			},
		}

		sh, err := ssqueue.NewCluster(getItemWrapper, ssqueue.NewMemKV(sys.NewRealClock()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		cm := newManualSemaphorePool(10, 50*time.Millisecond)
		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{}
			}),
		)

		scanCtx, scanCancel := context.WithCancel(ctx)
		defer scanCancel()
		var dispatched atomic.Int32
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: util.NewTrackingSemaphore(4),
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(context.Context, queue.ProcessItem) (queue.DispatchedItem, error) {
				dispatched.Add(1)
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		scanDone := make(chan error, 1)
		go func() { scanDone <- sh.Run(scanCtx, rt) }()

		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for uncommitted ambiguous ConfirmLease handling")
		}
		scanCancel()
		require.NoError(t, <-scanDone)

		require.Zero(t, dispatched.Load())
		require.Equal(t, int32(1), getItemCalls.Load())
		rels := cm.ReleaseCalls()
		require.Len(t, rels, 1)
		require.True(t, rels[0].ForceReleaseSemaphores, "uncommitted ConfirmLease must force-release manual semaphore immediately")
		require.Zero(t, cm.InUse(), "manual semaphore must be freed immediately")
	})

	t.Run("ambiguous_get_item_failure_aborts_and_force_releases_manual_semaphore", func(t *testing.T) {
		ctx := context.Background()
		runID := ulid.Make()
		qi := makeFinalizeStartItem(runID, "ambig-getitem-fail")
		payload, err := ssqueue.EncodeQueueItem(qi)
		require.NoError(t, err)
		ptr, _ := ssqueue.PointerKeyForItem(qi)
		itemHash := ssqueue.ItemIDHash(qi.ID)
		const leaseTok uint64 = (1 << 44) | 0x203

		var claimedOnce atomic.Bool
		var getItemCalls atomic.Int32
		doneCh := make(chan struct{})
		var doneOnce sync.Once

		fakeCli := &fakeClusterQueueClient{
			shardIDsFn: func() []uint32 { return []uint32{1} },
			claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
				if claimedOnce.CompareAndSwap(false, true) {
					return ssqueue.ClaimWorkResp{
						Pointer: ptr,
						Items: []stqueue.ClaimedItem{{
							Pointer:          ptr,
							ItemID:           []byte(qi.ID),
							ItemIDHash:       itemHash,
							GroupID:          [16]byte(runID),
							AtMS:             time.Now().UnixMilli(),
							Flags:            stqueue.ItemFlagFinalizeOnEmpty,
							Payload:          payload,
							LeaseToken:       leaseTok,
							LeaseExpiresAtMS: time.Now().Add(2 * time.Second).UnixMilli(),
							Provisional:      true,
						}},
					}, nil
				}
				<-ctx.Done()
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			},
			confirmLeaseFn: func(context.Context, stqueue.ConfirmLeaseReq) (int64, error) {
				return 0, context.DeadlineExceeded
			},
			unclaimAndParkFn: func(context.Context, stqueue.UnclaimAndParkReq) error {
				doneOnce.Do(func() { close(doneCh) })
				return nil
			},
		}
		getItemWrapper := &confirmAmbiguityClient{
			fakeClusterQueueClient: fakeCli,
			getItemFn: func(_ context.Context, _ stqueue.GetItemReq) (stqueue.StoredItem, error) {
				getItemCalls.Add(1)
				return stqueue.StoredItem{}, context.DeadlineExceeded
			},
		}

		sh, err := ssqueue.NewCluster(getItemWrapper, ssqueue.NewMemKV(sys.NewRealClock()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		cm := newManualSemaphorePool(10, 50*time.Millisecond)
		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{}
			}),
		)

		scanCtx, scanCancel := context.WithCancel(ctx)
		defer scanCancel()
		var dispatched atomic.Int32
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: util.NewTrackingSemaphore(4),
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(context.Context, queue.ProcessItem) (queue.DispatchedItem, error) {
				dispatched.Add(1)
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		scanDone := make(chan error, 1)
		go func() { scanDone <- sh.Run(scanCtx, rt) }()

		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for failed GetItem ConfirmLease handling")
		}
		scanCancel()
		require.NoError(t, <-scanDone)

		require.Zero(t, dispatched.Load())
		require.Equal(t, int32(1), getItemCalls.Load())
		rels := cm.ReleaseCalls()
		require.Len(t, rels, 1)
		require.True(t, rels[0].ForceReleaseSemaphores)
		require.Zero(t, cm.InUse())
	})

	t.Run("deterministic_err_arena_full_releases_manual_semaphore_without_get_item", func(t *testing.T) {
		ctx := context.Background()
		runID := ulid.Make()
		qi := makeFinalizeStartItem(runID, "det-arena-full")
		payload, err := ssqueue.EncodeQueueItem(qi)
		require.NoError(t, err)
		ptr, _ := ssqueue.PointerKeyForItem(qi)
		itemHash := ssqueue.ItemIDHash(qi.ID)
		const leaseTok uint64 = (1 << 44) | 0x303

		var claimedOnce atomic.Bool
		var getItemCalls atomic.Int32
		var unclaimCalls atomic.Int32
		var confirmCalled atomic.Bool

		fakeCli := &fakeClusterQueueClient{
			shardIDsFn: func() []uint32 { return []uint32{1} },
			claimWorkFn: func(ctx context.Context, req ssqueue.ClaimWorkReq) (ssqueue.ClaimWorkResp, error) {
				if claimedOnce.CompareAndSwap(false, true) {
					return ssqueue.ClaimWorkResp{
						Pointer: ptr,
						Items: []stqueue.ClaimedItem{{
							Pointer:          ptr,
							ItemID:           []byte(qi.ID),
							ItemIDHash:       itemHash,
							GroupID:          [16]byte(runID),
							AtMS:             time.Now().UnixMilli(),
							Flags:            stqueue.ItemFlagFinalizeOnEmpty,
							Payload:          payload,
							LeaseToken:       leaseTok,
							LeaseExpiresAtMS: time.Now().Add(2 * time.Second).UnixMilli(),
							Provisional:      true,
						}},
					}, nil
				}
				<-ctx.Done()
				return ssqueue.ClaimWorkResp{}, ctx.Err()
			},
			confirmLeaseFn: func(context.Context, stqueue.ConfirmLeaseReq) (int64, error) {
				confirmCalled.Store(true)
				return 0, stqueue.ErrArenaFull
			},
			unclaimAndParkFn: func(context.Context, stqueue.UnclaimAndParkReq) error {
				unclaimCalls.Add(1)
				return nil
			},
		}
		getItemWrapper := &confirmAmbiguityClient{
			fakeClusterQueueClient: fakeCli,
			getItemFn: func(_ context.Context, _ stqueue.GetItemReq) (stqueue.StoredItem, error) {
				getItemCalls.Add(1)
				return stqueue.StoredItem{}, stqueue.ErrNotFound
			},
		}

		sh, err := ssqueue.NewCluster(getItemWrapper, ssqueue.NewMemKV(sys.NewRealClock()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		cm := newManualSemaphorePool(10, 50*time.Millisecond)
		qp := makeTestProcessor(t, sh,
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{}
			}),
		)

		scanCtx, scanCancel := context.WithCancel(ctx)
		defer scanCancel()
		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: util.NewTrackingSemaphore(4),
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(context.Context, queue.ProcessItem) (queue.DispatchedItem, error) {
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		scanDone := make(chan error, 1)
		go func() { scanDone <- sh.Run(scanCtx, rt) }()

		waitClusterCond(t, 5*time.Second, "deterministic ConfirmLease release and unclaim", func() bool {
			return confirmCalled.Load() && len(cm.ReleaseCalls()) == 1 && unclaimCalls.Load() == 1
		})
		scanCancel()
		require.NoError(t, <-scanDone)

		require.Zero(t, getItemCalls.Load(), "deterministic ConfirmLease error must not call GetItem")
		require.Equal(t, int32(1), unclaimCalls.Load(), "ErrArenaFull still has a lease and must unclaim promptly")
		rels := cm.ReleaseCalls()
		require.Len(t, rels, 1)
		require.True(t, rels[0].ForceReleaseSemaphores)
		require.Zero(t, cm.InUse())
	})
}

// TestSSQueueFinalize_EmbeddedScannerNilCapacityManager verifies that an
// embedded ssqueue.Shard.Run with CapacityManager == nil still runs ConfirmLease
// for FinalizeOnEmpty Start jobs so queueengine.Table opts the run into runTracker
// and emits KindFinalize upon completion.
func TestSSQueueFinalize_EmbeddedScannerNilCapacityManager(t *testing.T) {
	ctx := context.Background()
	acctID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
	runID := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)

	shard, err := ssqueue.NewEmbedded("",
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(50*time.Millisecond),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	// explicitly construct a QueueProcessor with CapacityManager == nil.
	qp := makeTestProcessor(t, shard)
	require.Nil(t, qp.Options().CapacityManager)

	startData := makeItem(acctID, envID, fnID, runID, "embedded-nil-cm-start", queue.KindStart)
	startData.Identifier.AppID = appID
	_, err = shard.EnqueueItem(ctx, queue.QueueItem{
		ID:          "embedded-nil-cm-start",
		FunctionID:  fnID,
		WorkspaceID: envID,
		Data:        startData,
	}, time.Now().Add(-50*time.Millisecond), queue.EnqueueOpts{FinalizeOnEmpty: true})
	require.NoError(t, err)

	scanCtx, scanCancel := context.WithCancel(ctx)
	defer scanCancel()
	sem := util.NewTrackingSemaphore(4)

	var (
		startSeen   atomic.Bool
		finalizeGot = make(chan queue.QueueItem, 1)
		workerErr   atomic.Value
	)

	rt := queue.QueueScannerRuntime{
		WorkerSemaphore: sem,
		Leaser:          qp.(queue.QueueItemLeaser),
		Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
			defer sem.Release(1)
			var zero queue.DispatchedItem
			qi := item.I
			switch qi.Data.Kind {
			case queue.KindStart:
				st, err := shard.InspectTrackedRun(ctx, scope, runID)
				if err != nil {
					workerErr.Store(err)
					return zero, nil
				}
				if !st.Tracked || st.NormalJobs != 1 {
					workerErr.Store(fmt.Errorf("expected tracked run with NormalJobs=1 on Start dispatch, got %+v", st))
					return zero, nil
				}
				startSeen.Store(true)
				if err := shard.Dequeue(ctx, qi, queue.DequeueMatchItemLease()); err != nil {
					workerErr.Store(err)
				}
			case queue.KindFinalize:
				if err := shard.Dequeue(ctx, qi, queue.DequeueMatchItemLease()); err != nil {
					workerErr.Store(err)
					return zero, nil
				}
				select {
				case finalizeGot <- qi:
				default:
				}
			}
			return zero, nil
		},
	}

	scanDone := make(chan error, 1)
	go func() { scanDone <- shard.Run(scanCtx, rt) }()

	select {
	case fQI := <-finalizeGot:
		require.Equal(t, queue.KindFinalize, fQI.Data.Kind)
		require.Equal(t, ssqueue.FinalizeJobID(runID), fQI.ID)
		require.Equal(t, runID, fQI.Data.Identifier.RunID)
		require.Equal(t, appID, fQI.Data.Identifier.AppID)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for KindFinalize in embedded scanner with CapacityManager==nil (startSeen=%v err=%v)",
			startSeen.Load(), workerErr.Load())
	}

	scanCancel()
	require.NoError(t, <-scanDone)
	if v := workerErr.Load(); v != nil {
		t.Fatalf("worker error: %v", v)
	}
	require.True(t, startSeen.Load())

	stEnd, err := shard.InspectTrackedRun(ctx, scope, runID)
	require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
	require.False(t, stEnd.Tracked)
	require.Zero(t, stEnd.NormalJobs)
	require.False(t, stEnd.Finalizing)
}

type confirmAmbiguityClient struct {
	*fakeClusterQueueClient
	getItemFn func(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error)
}

func (c *confirmAmbiguityClient) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if c.getItemFn != nil {
		return c.getItemFn(ctx, req)
	}
	return c.fakeClusterQueueClient.GetItem(ctx, req)
}

// -----------------------------------------------------------------------------
// End-to-End 3-Node TCP Production Mount Tests
// -----------------------------------------------------------------------------

func TestSSQueueFinalize_3NodeTCP_ConcurrencyCapAndLostRun(t *testing.T) {
	// real 3-node TCP cluster: RF=2, NumKVShards=1, NumQueueShards=2,
	// DeferApply=true, bounded 2 MiB ArenaMaxBytes, real PebbleColdIndex,
	// real ODirectFIFOWheelStore.
	tc := newSSQueueFinalizeProdCluster(t, 2<<20)
	ctx := context.Background()

	qCli := ssqueue.NewClusterQueueClient(tc.client)
	kvCli := ssqueue.NewClusterKVBackend(tc.client)
	cqc, ok := qCli.(ssqueue.ClusterQueueClient)
	require.True(t, ok)
	shardIDs := cqc.QueueShardIDs()
	require.Len(t, shardIDs, 2)
	tbl := tc.coord.Table()

	shard, err := ssqueue.NewCluster(
		qCli,
		kvCli,
		ssqueue.WithName("finalize-3node-e2e"),
		ssqueue.WithClientID("worker-finalize-e2e"),
		ssqueue.WithClaimBatchSize(4),
		ssqueue.WithClaimPollTimeout(500*time.Millisecond),
		ssqueue.WithLeaseTTL(15*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shard.Close()) })

	// -------------------------------------------------------------------------
	// Subtest A: Function Concurrency Cap = 10, 30 Queued Starts,
	//            Inline Release Fails on Half -> F Releases All Slots!
	// -------------------------------------------------------------------------
	t.Run("A_concurrency_cap_10_inline_release_fails_F_releases_all", func(t *testing.T) {
		const (
			capLimit  = 10
			totalRuns = 30
		)
		acctID, envID, appID := uuid.New(), uuid.New(), uuid.New()
		fnA := findUUIDForQueueShard(t, tbl, shardIDs[0], 0xF10A)
		scopeA := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnA}

		cm := newManualSemaphorePool(capLimit, 30*time.Millisecond)
		qp := makeTestProcessor(t, shard,
			queue.WithNumWorkers(16),
			queue.WithCapacityManager(cm),
			queue.WithPartitionConstraintConfigGetter(func(context.Context, queue.PartitionIdentifier) queue.PartitionConstraintConfig {
				return queue.PartitionConstraintConfig{}
			}),
		)

		runIDs := make([]ulid.ULID, totalRuns)
		failInline := make(map[ulid.ULID]bool, totalRuns)
		now := time.Now().Add(-50 * time.Millisecond)

		for i := range totalRuns {
			runID := ulid.MustNew(ulid.Timestamp(now.Add(time.Duration(i)*time.Millisecond)), rand.Reader)
			runIDs[i] = runID
			if i%2 == 1 {
				failInline[runID] = true
			}
			jobID := fmt.Sprintf("cap-start-%02d", i)
			it := makeItem(acctID, envID, fnA, runID, jobID, queue.KindStart)
			it.Identifier.AppID = appID
			it.Semaphores = []constraintapi.Semaphore{
				{
					ID:      constraintapi.SemaphoreIDFn(fnA),
					Weight:  1,
					Release: constraintapi.SemaphoreReleaseManual,
				},
			}
			_, err := shard.EnqueueItem(ctx, queue.QueueItem{
				ID:          jobID,
				FunctionID:  fnA,
				WorkspaceID: envID,
				Data:        it,
			}, now.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{FinalizeOnEmpty: true})
			require.NoError(t, err)
		}

		// Before leasing, queued Starts MUST report Tracked == false.
		for _, rid := range runIDs {
			st, err := shard.InspectTrackedRun(ctx, scopeA, rid)
			require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "queued Start %s must not be tracked before lease confirm", rid)
			require.False(t, st.Tracked)
		}

		var (
			mu             sync.Mutex
			startedRuns    = make(map[ulid.ULID]int)
			finalizedRuns  = make(map[ulid.ULID]int)
			fReleasedSlots atomic.Int32
			activeRuns     atomic.Int32
			peakActiveRuns atomic.Int32
			workerErr      atomic.Value
			workerWG       sync.WaitGroup
			allDone        = make(chan struct{})
			allDoneOnce    sync.Once
		)

		recordPeak := func(cur int32) {
			for {
				prev := peakActiveRuns.Load()
				if cur <= prev || peakActiveRuns.CompareAndSwap(prev, cur) {
					return
				}
			}
		}

		sem := util.NewTrackingSemaphore(16)
		scanCtx, scanCancel := context.WithCancel(ctx)
		defer scanCancel()

		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Leaser:          qp.(queue.QueueItemLeaser),
			Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				workerWG.Add(1)
				go func(pi queue.ProcessItem) {
					defer workerWG.Done()
					defer sem.Release(1)
					qi := pi.I
					rid := qi.Data.Identifier.RunID

					switch qi.Data.Kind {
					case queue.KindStart:
						cur := activeRuns.Add(1)
						recordPeak(cur)
						time.Sleep(15 * time.Millisecond)

						if pi.CapacityLease != nil {
							pi.CapacityLease.KeepManualSemaphores()
							// Release the non-manual capacity lease while keeping manual semaphore.
							_, _ = cm.Release(ctx, &constraintapi.CapacityReleaseRequest{
								AccountID:              acctID,
								IdempotencyKey:         qi.ID,
								LeaseID:                pi.CapacityLease.LeaseID,
								ForceReleaseSemaphores: false,
							})
						}

						// half the runs intentionally fail inline release so ONLY F releases them.
						if !failInline[rid] {
							cm.ReleaseManual(rid)
							shard.CapacityReleased(ctx, qi)
						}
						activeRuns.Add(-1)

						if err := shard.Dequeue(ctx, qi); err != nil {
							workerErr.Store(fmt.Errorf("dequeue start %s: %w", qi.ID, err))
							return
						}
						mu.Lock()
						startedRuns[rid]++
						mu.Unlock()

					case queue.KindFinalize:
						status, err := shard.InspectTrackedRun(ctx, scopeA, rid)
						if err != nil {
							workerErr.Store(fmt.Errorf("InspectTrackedRun %s: %w", rid, err))
							return
						}
						if status.NormalJobs != 0 {
							workerErr.Store(fmt.Errorf("expected NormalJobs==0 for %s, got %d", rid, status.NormalJobs))
							return
						}
						if cm.ReleaseManual(rid) {
							fReleasedSlots.Add(1)
							shard.CapacityReleased(ctx, qi)
						}
						if err := shard.Dequeue(ctx, qi); err != nil {
							workerErr.Store(fmt.Errorf("dequeue finalize %s: %w", qi.ID, err))
							return
						}
						mu.Lock()
						finalizedRuns[rid]++
						if len(finalizedRuns) == totalRuns {
							allDoneOnce.Do(func() { close(allDone) })
						}
						mu.Unlock()

					default:
						workerErr.Store(fmt.Errorf("unexpected item kind %q", qi.Data.Kind))
					}
				}(item)
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		scanDone := make(chan error, 1)
		go func() { scanDone <- shard.Run(scanCtx, rt) }()

		select {
		case <-allDone:
		case <-time.After(25 * time.Second):
			mu.Lock()
			stCnt, finCnt := len(startedRuns), len(finalizedRuns)
			mu.Unlock()
			t.Fatalf("timed out waiting for 30 runs to finalize: started=%d finalized=%d inUse=%d err=%v",
				stCnt, finCnt, cm.InUse(), workerErr.Load())
		}

		scanCancel()
		require.NoError(t, <-scanDone)
		workerWG.Wait()

		if v := workerErr.Load(); v != nil {
			t.Fatalf("worker error: %v", v)
		}

		mu.Lock()
		require.Len(t, startedRuns, totalRuns)
		require.Len(t, finalizedRuns, totalRuns)
		mu.Unlock()

		require.LessOrEqual(t, int(peakActiveRuns.Load()), capLimit, "peak concurrent active runs must not exceed cap=10")
		require.LessOrEqual(t, cm.PeakInUse(), capLimit, "peak manual semaphore usage must not exceed cap=10")
		require.Equal(t, int32(totalRuns/2), fReleasedSlots.Load(), "F must have released every slot whose inline release failed")
		require.Zero(t, cm.InUse(), "all 10 manual semaphore slots must be back at 0 in-use at quiescence")

		for _, rid := range runIDs {
			st, err := shard.InspectTrackedRun(ctx, scopeA, rid)
			require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "run %s must be untracked at quiescence", rid)
			require.False(t, st.Tracked)
			require.Zero(t, st.NormalJobs)
			require.False(t, st.Finalizing)
		}
	})

	// -------------------------------------------------------------------------
	// Subtest B: 20-Confirmed-Expiry Start Scavenge-Drop -> Single KindFinalize
	// -------------------------------------------------------------------------
	t.Run("B_20_confirmed_expiry_scavenge_drop_single_KindFinalize", func(t *testing.T) {
		acctID, envID, appID := uuid.New(), uuid.New(), uuid.New()
		fnB := findUUIDForQueueShard(t, tbl, shardIDs[1], 0xF20B)
		scopeB := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnB}
		runLost := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)

		startData := makeItem(acctID, envID, fnB, runLost, "lost-start", queue.KindStart)
		startData.Identifier.AppID = appID
		startQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          "lost-start",
			FunctionID:  fnB,
			WorkspaceID: envID,
			Data:        startData,
		}, time.Now().Add(-50*time.Millisecond), queue.EnqueueOpts{FinalizeOnEmpty: true})
		require.NoError(t, err)

		startPtr, _ := ssqueue.PointerKeyForItem(startQI)

		// 1. Provisional expiries must NOT track the run or drop the Start job.
		for range 3 {
			var ci stqueue.ClaimedItem
			waitClusterCond(t, 5*time.Second, "claim Start provisionally", func() bool {
				cb, err := shard.Client().ClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:     startPtr,
					MaxItems:    1,
					LookaheadMS: 5_000,
					LeaseTTLMS:  30,
					Provisional: true,
					ClientID:    "prov-expire-test",
				})
				if err != nil || len(cb.Items) == 0 {
					return false
				}
				ci = cb.Items[0]
				return true
			})
			require.True(t, ci.Provisional)
			time.Sleep(50 * time.Millisecond)
			waitClusterCond(t, 5*time.Second, "scavenge expired provisional lease", func() bool {
				_, _ = shard.Client().Scavenge(ctx, stqueue.ScavengeReq{MaxItems: 32})
				stored, gErr := shard.Client().GetItem(ctx, stqueue.GetItemReq{
					ItemIDHash: ci.ItemIDHash,
					Pointer:    &startPtr,
					GroupScope: startPtr.Scope.L4,
				})
				return gErr == nil && !stored.InProgress
			})
		}

		st, err := shard.InspectTrackedRun(ctx, scopeB, runLost)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "provisional expiries must never track the run")
		require.False(t, st.Tracked)
		exists, err := shard.ItemExists(ctx, scopeB, startQI.ID)
		require.NoError(t, err)
		require.True(t, exists, "provisional expiries must never drop Start")

		// 2. confirm and expire the Start lease ScavengeDropLimit (20) times.
		for attempt := 1; attempt <= queueengine.ScavengeDropLimit; attempt++ {
			var ci stqueue.ClaimedItem
			waitClusterCond(t, 5*time.Second, fmt.Sprintf("claim Start for confirmed expiry %d", attempt), func() bool {
				cb, err := shard.Client().ClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:     startPtr,
					MaxItems:    1,
					LookaheadMS: 5_000,
					LeaseTTLMS:  2_000,
					Provisional: true,
					ClientID:    "confirmed-expire-test",
				})
				if err != nil || len(cb.Items) == 0 {
					return false
				}
				ci = cb.Items[0]
				return true
			})

			_, err := shard.Client().ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
				ItemIDHash: ci.ItemIDHash,
				LeaseToken: ci.LeaseToken,
				LeaseTTLMS: 30,
				ClientID:   "confirmed-expire-test",
			})
			require.NoError(t, err)

			if attempt == 1 {
				st1, err := shard.InspectTrackedRun(ctx, scopeB, runLost)
				require.NoError(t, err)
				require.True(t, st1.Tracked, "first ConfirmLease must track the run")
				require.Equal(t, uint32(1), st1.NormalJobs)
				require.False(t, st1.Finalizing)
			}

			time.Sleep(50 * time.Millisecond)
			waitClusterCond(t, 5*time.Second, fmt.Sprintf("scavenge confirmed expiry %d", attempt), func() bool {
				_, _ = shard.Client().Scavenge(ctx, stqueue.ScavengeReq{MaxItems: 32})
				if attempt < queueengine.ScavengeDropLimit {
					stored, gErr := shard.Client().GetItem(ctx, stqueue.GetItemReq{
						ItemIDHash: ci.ItemIDHash,
						Pointer:    &startPtr,
						GroupScope: startPtr.Scope.L4,
					})
					return gErr == nil && !stored.InProgress
				}
				stAfter, iErr := shard.InspectTrackedRun(ctx, scopeB, runLost)
				return iErr == nil && stAfter.Tracked && stAfter.NormalJobs == 0 && stAfter.Finalizing
			})
		}

		// Start was scavenge-dropped; F is now live.
		exists, err = shard.ItemExists(ctx, scopeB, startQI.ID)
		require.NoError(t, err)
		require.False(t, exists, "Start must be dropped after 20 confirmed lease expiries")

		// 3. Scanner.Run() claims, decodes F as KindFinalize with exact IDs, and acks it.
		scanCtx, scanCancel := context.WithCancel(ctx)
		defer scanCancel()
		sem := util.NewTrackingSemaphore(4)
		var finalizeItems []queue.QueueItem
		var fMu sync.Mutex
		gotF := make(chan struct{})
		var gotFOnce sync.Once

		rt := queue.QueueScannerRuntime{
			WorkerSemaphore: sem,
			Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem.Release(1)
				if item.I.Data.Identifier.RunID == runLost {
					fMu.Lock()
					finalizeItems = append(finalizeItems, item.I)
					fMu.Unlock()
					if deqErr := shard.Dequeue(ctx, item.I); deqErr == nil {
						gotFOnce.Do(func() { close(gotF) })
					}
				}
				var zero queue.DispatchedItem
				return zero, nil
			},
		}

		scanDone := make(chan error, 1)
		go func() { scanDone <- shard.Run(scanCtx, rt) }()

		select {
		case <-gotF:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for Scanner to claim & ack KindFinalize after scavenge drop")
		}

		time.Sleep(150 * time.Millisecond)
		scanCancel()
		require.NoError(t, <-scanDone)

		fMu.Lock()
		require.Len(t, finalizeItems, 1, "scavenge-dropped Start must produce exactly one KindFinalize")
		fQI := finalizeItems[0]
		fMu.Unlock()

		require.Equal(t, queue.KindFinalize, fQI.Data.Kind)
		require.Equal(t, ssqueue.FinalizeJobID(runLost), fQI.ID)
		require.Equal(t, acctID, fQI.Data.Identifier.AccountID)
		require.Equal(t, envID, fQI.WorkspaceID)
		require.Equal(t, envID, fQI.Data.Identifier.WorkspaceID)
		require.Equal(t, appID, fQI.Data.Identifier.AppID)
		require.Equal(t, fnB, fQI.FunctionID)
		require.Equal(t, fnB, fQI.Data.Identifier.WorkflowID)
		require.Equal(t, runLost, fQI.Data.Identifier.RunID)

		stFinal, err := shard.InspectTrackedRun(ctx, scopeB, runLost)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked)
		require.False(t, stFinal.Tracked)
		require.Zero(t, stFinal.NormalJobs)
		require.False(t, stFinal.Finalizing)
	})

	// -------------------------------------------------------------------------
	// subtest C.  PauseScope L4 and L1 while F is queued, and the re-arm guard
	// for a live job
	// -------------------------------------------------------------------------
	t.Run("C_pause_scope_L4_and_L1_immunity_and_step3_live_job_guard", func(t *testing.T) {
		acctC, envC, appC := uuid.New(), uuid.New(), uuid.New()
		fnC := findUUIDForQueueShard(t, tbl, shardIDs[0], 0xF30C)
		scopeC := queue.Scope{AccountID: acctC, EnvID: envC, FunctionID: fnC}

		// part 1: trigger F for runPaused, then pause BOTH L4 and L1 before Scanner runs.
		runPaused := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
		startData := makeItem(acctC, envC, fnC, runPaused, "pause-start", queue.KindStart)
		startData.Identifier.AppID = appC
		startQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          "pause-start",
			FunctionID:  fnC,
			WorkspaceID: envC,
			Data:        startData,
		}, time.Now().Add(-50*time.Millisecond), queue.EnqueueOpts{FinalizeOnEmpty: true})
		require.NoError(t, err)
		lid, err := shard.Lease(ctx, startQI, 10*time.Second, time.Now())
		require.NoError(t, err)
		startQI.LeaseID = lid
		require.NoError(t, shard.Dequeue(ctx, startQI, queue.DequeueMatchItemLease()))

		// also enqueue a normal job on fnC to prove normal jobs stay paused while F runs.
		pausedNormalQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          "paused-normal",
			FunctionID:  fnC,
			WorkspaceID: envC,
			Data:        makeItem(acctC, envC, fnC, ulid.Make(), "paused-normal", queue.KindEdge),
		}, time.Now().Add(-50*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)

		require.NoError(t, shard.PauseScope(ctx, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL4, ScopeID: fnC}))
		require.NoError(t, shard.PauseScope(ctx, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL1, ScopeID: acctC}))

		scanCtx1, scanCancel1 := context.WithCancel(ctx)
		defer scanCancel1()
		sem1 := util.NewTrackingSemaphore(4)
		gotPausedF := make(chan queue.QueueItem, 1)
		var normalRanWhilePaused atomic.Int32

		rt1 := queue.QueueScannerRuntime{
			WorkerSemaphore: sem1,
			Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem1.Release(1)
				if item.I.Data.Identifier.RunID == runPaused && item.I.Data.Kind == queue.KindFinalize {
					require.NoError(t, shard.Dequeue(ctx, item.I))
					select {
					case gotPausedF <- item.I:
					default:
					}
				} else if item.I.ID == pausedNormalQI.ID {
					normalRanWhilePaused.Add(1)
				}
				var zero queue.DispatchedItem
				return zero, nil
			},
		}
		scanDone1 := make(chan error, 1)
		go func() { scanDone1 <- shard.Run(scanCtx1, rt1) }()

		select {
		case fQI := <-gotPausedF:
			require.Equal(t, queue.KindFinalize, fQI.Data.Kind)
			require.Equal(t, runPaused, fQI.Data.Identifier.RunID)
			require.Equal(t, appC, fQI.Data.Identifier.AppID)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for KindFinalize while L4 and L1 are paused")
		}

		time.Sleep(150 * time.Millisecond)
		scanCancel1()
		require.NoError(t, <-scanDone1)
		require.Zero(t, normalRanWhilePaused.Load(), "normal job must stay paused under L4+L1 PauseScope")

		// clean up paused normal job and unpause scopes.
		require.NoError(t, shard.CancelItem(ctx, pausedNormalQI.ID))
		require.NoError(t, shard.UnpauseScope(ctx, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL4, ScopeID: fnC}))
		require.NoError(t, shard.UnpauseScope(ctx, stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL1, ScopeID: acctC}))

		// part 2.  the re-arm guard for a live job.  a late job is enqueued while
		// F #1 is live.
		runLate := ulid.MustNew(ulid.Timestamp(time.Now()), rand.Reader)
		lateStartData := makeItem(acctC, envC, fnC, runLate, "late-start", queue.KindStart)
		lateStartData.Identifier.AppID = appC
		lateStartQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          "late-start",
			FunctionID:  fnC,
			WorkspaceID: envC,
			Data:        lateStartData,
		}, time.Now().Add(-50*time.Millisecond), queue.EnqueueOpts{FinalizeOnEmpty: true})
		require.NoError(t, err)
		lateLid, err := shard.Lease(ctx, lateStartQI, 10*time.Second, time.Now())
		require.NoError(t, err)
		lateStartQI.LeaseID = lateLid
		require.NoError(t, shard.Dequeue(ctx, lateStartQI, queue.DequeueMatchItemLease()))

		// F #1 is now live.  Enqueue a late normal job for runLate scheduled 400ms out
		// so F #1 runs first while the late job is live!
		lateEdgeData := makeItem(acctC, envC, fnC, runLate, "late-edge", queue.KindEdge)
		lateEdgeData.Identifier.AppID = appC
		lateEdgeQI, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          "late-edge",
			FunctionID:  fnC,
			WorkspaceID: envC,
			Data:        lateEdgeData,
		}, time.Now().Add(400*time.Millisecond), queue.EnqueueOpts{})
		require.NoError(t, err)

		// verify InspectTrackedRun reports NormalJobs==1 and Finalizing==true.
		stLate, err := shard.InspectTrackedRun(ctx, scopeC, runLate)
		require.NoError(t, err)
		require.True(t, stLate.Tracked)
		require.Equal(t, uint32(1), stLate.NormalJobs)
		require.True(t, stLate.Finalizing)

		scanCtx2, scanCancel2 := context.WithCancel(ctx)
		defer scanCancel2()
		sem2 := util.NewTrackingSemaphore(4)

		var (
			skippedFCount atomic.Int32
			lateEdgeRan   atomic.Int32
			finalizedCnt  atomic.Int32
			finalizedCh   = make(chan struct{})
			finalizedOnce sync.Once
			workerErr2    atomic.Value
		)

		rt2 := queue.QueueScannerRuntime{
			WorkerSemaphore: sem2,
			Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				defer sem2.Release(1)
				var zero queue.DispatchedItem
				qi := item.I
				if qi.Data.Identifier.RunID != runLate {
					return zero, nil
				}
				switch qi.Data.Kind {
				case queue.KindFinalize:
					st, iErr := shard.InspectTrackedRun(ctx, scopeC, runLate)
					if iErr != nil {
						workerErr2.Store(iErr)
						return zero, nil
					}
					if st.NormalJobs > 0 {
						// the re-arm guard acks F #1 without finalizing.
						skippedFCount.Add(1)
						if err := shard.Dequeue(ctx, qi); err != nil {
							workerErr2.Store(err)
						}
						return zero, nil
					}
					// F #2 after late job completes: finalize & ack!
					finalizedCnt.Add(1)
					if err := shard.Dequeue(ctx, qi); err != nil {
						workerErr2.Store(err)
						return zero, nil
					}
					finalizedOnce.Do(func() { close(finalizedCh) })

				case queue.KindEdge:
					if qi.ID == lateEdgeQI.ID {
						lateEdgeRan.Add(1)
						if err := shard.Dequeue(ctx, qi); err != nil {
							workerErr2.Store(err)
						}
					}
				}
				return zero, nil
			},
		}

		scanDone2 := make(chan error, 1)
		go func() { scanDone2 <- shard.Run(scanCtx2, rt2) }()

		select {
		case <-finalizedCh:
		case <-time.After(15 * time.Second):
			t.Fatalf("timed out waiting for F #2 after late job: skippedF=%d lateEdge=%d finalized=%d err=%v",
				skippedFCount.Load(), lateEdgeRan.Load(), finalizedCnt.Load(), workerErr2.Load())
		}

		scanCancel2()
		require.NoError(t, <-scanDone2)

		if v := workerErr2.Load(); v != nil {
			t.Fatalf("worker error: %v", v)
		}
		require.Equal(t, int32(1), skippedFCount.Load(), "F #1 must observe NormalJobs==1 and ack without finalizing")
		require.Equal(t, int32(1), lateEdgeRan.Load(), "late normal job must run and ack")
		require.Equal(t, int32(1), finalizedCnt.Load(), "F #2 must arrive and finalize once late job completes")

		stEnd, err := shard.InspectTrackedRun(ctx, scopeC, runLate)
		require.ErrorIs(t, err, stqueue.ErrRunNotTracked, "runLate must be untracked after F #2 acks")
		require.False(t, stEnd.Tracked)
		require.Zero(t, stEnd.NormalJobs)
		require.False(t, stEnd.Finalizing)
	})
}
