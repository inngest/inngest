package queueclient

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	localPartID partition.PartitionID    = 1
	localEpoch  partition.OwnershipEpoch = 1
)

// LocalBackend leases and stores queue items in the current process using a
// single-partition *cluster.QueueGroup. It owns the ready bucket scheduler and
// background maintenance work that promotes due cold items and scavenges
// expired leases. With a data directory, it recovers the queue from disk.
type LocalBackend struct {
	clk     sys.Clock
	opts    LocalOptions
	shardID uint32
	hub     *queueengine.ReadyHub
	group   *cluster.QueueGroup

	// Backing resources owned by LocalBackend and closed in Close().
	wal         *wal.WAL
	walCoord    *wal.NodeWALCoordinator
	pool        *pebblepool.Pool
	memPool     *pebblepool.MemPool
	arenaBudget *queueengine.ElasticArenaBudget
	readPool    *coldlog.ReadBufferPool
	coldIOPool  *sys.IOPool
	coldFDCache *coldlog.SharedFDCache

	stopOnce   sync.Once
	stopCh     chan struct{}
	stopCtx    context.Context
	stopCancel context.CancelFunc
	wg         sync.WaitGroup
	closed     atomic.Bool
}

// LocalOptions sets up the clock, scheduler, and storage for OpenLocal.
type LocalOptions struct {
	Clock                            sys.Clock
	LeaseTTL                         time.Duration
	ProvisionalLeaseTTL              time.Duration
	ReadySelectorTopN                int
	ReadySelectorScopeCap            int
	ReadyHubMaxEntries               int
	ReadyHubMaxEntriesPerScope       int
	ReadyHubMaxEntriesPerL1          int
	ReadyHubOverflowProbeInterval    uint64
	ReadyHubRotationDispatchInterval uint64
	MaintenanceInterval              time.Duration
	ShardID                          uint32
	WALDelay                         time.Duration
	ArenaMaxBytes                    int64
	DirectColdLeadMS                 int64
}

// OpenLocal opens an in-memory queue when dir is empty. With a directory, it
// opens or recovers a durable queue backed by WAL, pebblepool, and coldlog.
func OpenLocal(ctx context.Context, dir string, o LocalOptions) (*LocalBackend, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if o.Clock == nil {
		o.Clock = sys.NewRealClock()
	}
	if o.MaintenanceInterval <= 0 {
		o.MaintenanceInterval = cluster.DefaultQueueLeaderInterval
	}
	shardID := o.ShardID
	if shardID == 0 {
		shardID = 1
	}

	hub := queueengine.NewReadyHubWithOptions(queueengine.ReadyHubOptions{
		Clock:                    o.Clock,
		TopN:                     o.ReadySelectorTopN,
		ScopeCap:                 o.ReadySelectorScopeCap,
		MaxEntries:               o.ReadyHubMaxEntries,
		MaxEntriesPerScope:       o.ReadyHubMaxEntriesPerScope,
		MaxEntriesPerL1:          o.ReadyHubMaxEntriesPerL1,
		OverflowProbeInterval:    o.ReadyHubOverflowProbeInterval,
		RotationDispatchInterval: o.ReadyHubRotationDispatchInterval,
	})

	stopCtx, stopCancel := context.WithCancel(context.Background())
	lb := &LocalBackend{
		clk:        o.Clock,
		opts:       o,
		shardID:    shardID,
		hub:        hub,
		stopCh:     make(chan struct{}),
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
	}

	opened := false
	cleanup := func() {
		stopCancel()
		hub.ClearPriorityResolvers()
		hub.Close()
		if lb.group != nil {
			_ = lb.group.Close()
		}
		if lb.walCoord != nil {
			_ = lb.walCoord.Close()
		}
		if lb.wal != nil {
			_ = lb.wal.Close()
		}
		if lb.pool != nil {
			_ = lb.pool.Close()
		}
		if lb.memPool != nil {
			_ = lb.memPool.Close()
		}
		if lb.arenaBudget != nil {
			lb.arenaBudget.Close()
		}
		if lb.readPool != nil {
			lb.readPool.Close()
		}
		if lb.coldIOPool != nil {
			lb.coldIOPool.Close()
		}
		if lb.coldFDCache != nil {
			lb.coldFDCache.Close()
		}
	}
	defer func() {
		if !opened {
			cleanup()
		}
	}()

	arenaTotal := o.ArenaMaxBytes
	if arenaTotal < 0 {
		arenaTotal = 0
	} else if arenaTotal == 0 {
		arenaTotal = cluster.DefaultQueueNodeArenaBudgetBytes
	}
	lb.arenaBudget = queueengine.NewElasticArenaBudget(queueengine.ArenaBudgetConfig{
		TotalBytes: arenaTotal,
	})
	var err error
	lb.readPool, err = coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   cluster.DefaultQueueReadPoolMaxBytes,
		MaxTenantBytes: cluster.DefaultQueueReadPoolMaxTenantBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("queueclient: create read buffer pool: %w", err)
	}
	lb.coldIOPool = sys.NewIOPool(2, dir == "")
	lb.coldFDCache = coldlog.NewSharedFDCache(64)

	qgCfg := cluster.QueueGroupConfig{
		GroupID:                   shardID,
		NodeID:                    "local",
		Clock:                     o.Clock,
		InitialRole:               queueengine.RolePrimary,
		StartFenced:               false,
		CommitTracking:            false,
		DeferEngineApply:          false,
		ReadyHub:                  hub,
		ArenaBudget:               lb.arenaBudget,
		ReadBufferPool:            lb.readPool,
		ColdLogIOPool:             lb.coldIOPool,
		ColdLogSharedFDCache:      lb.coldFDCache,
		DirectColdLeadMS:          o.DirectColdLeadMS,
		ColdStoreDirectColdLeadMS: o.DirectColdLeadMS,
	}

	if dir == "" {
		mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, o.Clock)
		if err != nil {
			return nil, fmt.Errorf("queueclient: open mem pebblepool: %w", err)
		}
		lb.memPool = mp
		var (
			fsMu sync.Mutex
			byID = make(map[partition.PartitionID]*sim.SimFS)
		)
		qgCfg.MemDB = mp.DBForGroup(shardID)
		qgCfg.ColdLogFSFactory = func(partID partition.PartitionID) (sys.FileStore, error) {
			fsMu.Lock()
			defer fsMu.Unlock()
			if fs, ok := byID[partID]; ok {
				return fs, nil
			}
			fs := sim.NewSimFS(sim.NewRand(uint64(shardID)*1000 + uint64(partID)*17 + 1))
			byID[partID] = fs
			return fs, nil
		}
		qgCfg.ColdLogRemoveFS = func(partID partition.PartitionID) error {
			fsMu.Lock()
			delete(byID, partID)
			fsMu.Unlock()
			return nil
		}
	} else {
		walFS, err := sys.NewOSFileStore(filepath.Join(dir, "wal"))
		if err != nil {
			return nil, fmt.Errorf("queueclient: open wal dir: %w", err)
		}
		metaFS, err := sys.NewOSFileStore(filepath.Join(dir, "meta"))
		if err != nil {
			return nil, fmt.Errorf("queueclient: open meta dir: %w", err)
		}
		coldLogDir := filepath.Join(dir, "coldlog")
		if err := os.MkdirAll(coldLogDir, 0o755); err != nil {
			return nil, fmt.Errorf("queueclient: mkdir coldlog dir: %w", err)
		}
		snapDir := filepath.Join(dir, "snap")
		if err := os.MkdirAll(snapDir, 0o755); err != nil {
			return nil, fmt.Errorf("queueclient: mkdir snap dir: %w", err)
		}

		walOpts := []wal.Option{
			wal.WithClock(o.Clock),
			wal.WithPerShardLSN(true),
		}
		if o.WALDelay > 0 {
			walOpts = append(walOpts, wal.WithWALDelay(o.WALDelay))
		}
		w, err := wal.Open(walFS, walOpts...)
		if err != nil {
			return nil, fmt.Errorf("queueclient: open wal: %w", err)
		}
		lb.wal = w
		coord := wal.NewNodeWALCoordinator(w, o.Clock)
		lb.walCoord = coord

		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:   filepath.Join(dir, "pebble"),
			Class: pebblepool.ClassQueue,
			NumDBs: 1,
			Clock: o.Clock,
		})
		if err != nil {
			return nil, fmt.Errorf("queueclient: open pebblepool: %w", err)
		}
		lb.pool = pool

		qgCfg.WAL = w
		qgCfg.WALCoord = coord
		qgCfg.PebbleDB = pool.DBForGroup(shardID)
		qgCfg.ColdLogDir = coldLogDir
		qgCfg.SnapshotDir = snapDir
		qgCfg.MetaFS = metaFS
	}

	qg, err := cluster.OpenQueueGroup(qgCfg)
	if err != nil {
		return nil, fmt.Errorf("queueclient: open queue group: %w", err)
	}
	lb.group = qg

	tbl := &cluster.Table{
		Version: 1,
		Shards: map[uint32]cluster.ShardRow{
			shardID: {
				ShardID: shardID,
				Kind:    cluster.ShardKindQueue,
			},
		},
		QueueShardIDs: []uint32{shardID},
		Partitions: map[partition.PartitionID]cluster.PartitionRow{
			localPartID: {
				PartitionID:    localPartID,
				Kind:           cluster.ShardKindQueue,
				OwnerGroupID:   shardID,
				OwnershipEpoch: localEpoch,
				OwnerActivated: true,
			},
		},
	}
	if err := qg.SyncPartitionsFromTable(tbl); err != nil {
		return nil, fmt.Errorf("queueclient: activate local partition: %w", err)
	}
	qg.OnBecamePrimary()
	if err := qg.SyncReadyHub(ctx); err != nil {
		return nil, fmt.Errorf("queueclient: sync ready hub: %w", err)
	}

	lb.wg.Add(1)
	go lb.maintenanceLoop()

	opened = true
	return lb, nil
}

func (b *LocalBackend) maintenanceLoop() {
	defer b.wg.Done()
	tick := time.NewTicker(b.opts.MaintenanceInterval)
	defer tick.Stop()

	for {
		select {
		case <-b.stopCh:
			return
		case <-tick.C:
			if b.closed.Load() {
				return
			}
			nowMS := b.clk.NowMS()
			_, _ = b.group.Scavenge(b.stopCtx, localPartID, localEpoch, stqueue.ScavengeReq{MaxItems: 128})
			_, _ = b.group.PromoteDueColdPointers(b.stopCtx, nowMS)
			_, _ = b.group.FlushColdPendingSSTIfNeeded(b.stopCtx)
			_, _ = b.group.RunColdGC(b.stopCtx, cluster.DefaultQueueColdLogSealIdleAge)
			b.hub.ReleaseExpiredDeferrals(nowMS)
			b.group.PruneClaimReplays(nowMS)
		}
	}
}

// PromoteDue immediately promotes any due cold items and wakes eligible buckets
// at the current clock timestamp.
func (b *LocalBackend) PromoteDue(ctx context.Context) (int, error) {
	if b.closed.Load() {
		return 0, stqueue.ErrClosed
	}
	nowMS := b.clk.NowMS()
	n, err := b.group.PromoteDueColdPointers(ctx, nowMS)
	if err == nil {
		b.hub.ReleaseExpiredDeferrals(nowMS)
	}
	return n, err
}

// UnparkExpired immediately promotes due cold items and releases expired
// deferrals at the current clock timestamp.
func (b *LocalBackend) UnparkExpired(ctx context.Context) (int, error) {
	if b.closed.Load() {
		return 0, stqueue.ErrClosed
	}
	nowMS := b.clk.NowMS()
	n, err := b.group.PromoteDueColdPointers(ctx, nowMS)
	if err == nil {
		b.hub.ReleaseExpiredDeferrals(nowMS)
	}
	return n, err
}

// FlushAndCheckpoint flushes WAL commits and writes a durable checkpoint when
// backed by a durable directory. Returns (0, nil) in memory mode.
func (b *LocalBackend) FlushAndCheckpoint(ctx context.Context) (uint64, error) {
	if b.closed.Load() {
		return 0, stqueue.ErrClosed
	}
	if b.wal == nil {
		return 0, nil
	}
	if err := b.wal.Flush(); err != nil {
		return 0, err
	}
	return b.group.Checkpoint(ctx)
}

// ReadyHub exposes the underlying *queueengine.ReadyHub for diagnostics and tests.
func (b *LocalBackend) ReadyHub() *queueengine.ReadyHub {
	return b.hub
}

// ShardID identifies the local queue shard.
func (b *LocalBackend) ShardID() uint32 {
	return b.shardID
}

// AppliedLSN returns the highest applied group LSN on the local QueueGroup.
func (b *LocalBackend) AppliedLSN() uint64 {
	if b == nil || b.group == nil {
		return 0
	}
	return b.group.AppliedLSN()
}

// QueueGroup exposes the underlying *cluster.QueueGroup.
func (b *LocalBackend) QueueGroup() *cluster.QueueGroup {
	return b.group
}

func (b *LocalBackend) Enqueue(ctx context.Context, req stqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
	if b.closed.Load() {
		return stqueue.EnqueueResp{}, stqueue.ErrClosed
	}
	resp, err := b.group.Enqueue(ctx, localPartID, localEpoch, req)
	return stqueue.EnqueueResp{
		LSN:             uint64(resp.Seq),
		ItemIDHash:      resp.ItemKey,
		ExistingGroupID: resp.ExistingGroupID,
	}, err
}

func (b *LocalBackend) SetScopePriority(ctx context.Context, req stqueue.SetScopePriorityReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.SetScopePriority(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) PauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.PauseScope(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) UnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.UnpauseScope(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
	if b.closed.Load() {
		return false, stqueue.ErrClosed
	}
	return b.group.IsScopePaused(ctx, localPartID, localEpoch, level, scopeID)
}

func (b *LocalBackend) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if b.closed.Load() {
		return stqueue.StoredItem{}, stqueue.ErrClosed
	}
	return b.group.GetItem(ctx, localPartID, localEpoch, req.ItemIDHash)
}

func (b *LocalBackend) PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
	if b.closed.Load() {
		return stqueue.PeekPointerResp{}, stqueue.ErrClosed
	}
	items, err := b.group.PeekPointer(ctx, localPartID, localEpoch, req)
	if err != nil {
		return stqueue.PeekPointerResp{}, err
	}
	return stqueue.PeekPointerResp{Items: items}, nil
}

func (b *LocalBackend) ScopeStats(ctx context.Context, scope stqueue.ScopePath, level uint8) (stqueue.ScopeStatsResp, error) {
	if b.closed.Load() {
		return stqueue.ScopeStatsResp{}, stqueue.ErrClosed
	}
	return b.group.ScopeStats(ctx, localPartID, localEpoch, scope, level)
}

func (b *LocalBackend) ListPointers(ctx context.Context, scope stqueue.ScopePath, level uint8) ([]stqueue.PointerSummary, error) {
	if b.closed.Load() {
		return nil, stqueue.ErrClosed
	}
	return b.group.ListPointers(ctx, localPartID, localEpoch, scope, level)
}

func (b *LocalBackend) ReadyPointers(ctx context.Context) ([]stqueue.ReadyEvent, error) {
	if b.closed.Load() {
		return nil, stqueue.ErrClosed
	}
	return b.group.ReadyPointers(ctx, localPartID, localEpoch)
}

func (b *LocalBackend) MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.MutateItemByID(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) GetSingleton(ctx context.Context, scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
	if b.closed.Load() {
		return [16]byte{}, false, stqueue.ErrClosed
	}
	return b.group.GetSingletonRunID(ctx, localPartID, localEpoch, scopeL4, keyHash)
}

func (b *LocalBackend) ReleaseSingleton(ctx context.Context, req stqueue.ReleaseSingletonReq) ([16]byte, bool, error) {
	if b.closed.Load() {
		return [16]byte{}, false, stqueue.ErrClosed
	}
	return b.group.ReleaseSingleton(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) InspectRun(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error) {
	if b.closed.Load() {
		return stqueue.InspectRunResp{}, stqueue.ErrClosed
	}
	resp, err := b.group.InspectRun(ctx, localPartID, localEpoch, scopeL4, groupID)
	if err != nil {
		return stqueue.InspectRunResp{}, err
	}
	if !resp.Tracked {
		return stqueue.InspectRunResp{}, stqueue.ErrRunNotTracked
	}
	return resp, nil
}

func (b *LocalBackend) defaultLeaseTTLMS(provisional bool, ttlMS int64) int64 {
	if ttlMS > 0 {
		return ttlMS
	}
	if provisional {
		if b.opts.ProvisionalLeaseTTL > 0 {
			return b.opts.ProvisionalLeaseTTL.Milliseconds()
		}
		return stqueue.DefaultProvisionalTTLMS
	}
	if b.opts.LeaseTTL > 0 {
		return b.opts.LeaseTTL.Milliseconds()
	}
	return stqueue.DefaultLeaseTTLMS
}

func (b *LocalBackend) ClaimWork(ctx context.Context, req ClaimWorkReq) (ClaimWorkResp, error) {
	if b.closed.Load() {
		return ClaimWorkResp{}, stqueue.ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	leaseTTLMS := b.defaultLeaseTTLMS(req.Provisional, req.LeaseTTLMS)
	// Fast non-blocking try under the caller's ctx before arming a short
	// long-poll deadline so claiming already-due work cannot abort an in-flight
	// WAL commit with ErrMutationOutcomeUnknown under slow/invariant builds.
	if req.Timeout > 0 {
		fastResp, fastErr := b.group.ClaimWork(ctx, localPartID, localEpoch, stqueue.ClaimWorkReq{
			OwnerID:     req.OwnerID,
			Seq:         req.Seq,
			ClientID:    req.ClientID,
			MaxItems:    req.MaxItems,
			LeaseTTLMS:  leaseTTLMS,
			Provisional: req.Provisional,
			LookaheadMS: req.LookaheadMS,
			MaxWait:     0,
			ShardID:     b.shardID,
		})
		if fastErr != nil {
			return ClaimWorkResp{}, fastErr
		}
		if len(fastResp.Items) > 0 {
			return ClaimWorkResp{
				Pointer:        fastResp.Pointer,
				Items:          fastResp.Items,
				RemainingCount: fastResp.RemainingCount,
				NextAtMS:       fastResp.NextAtMS,
			}, nil
		}
	}

	// Use a wall-clock timeout context so ClaimWork returns even when a test
	// pauses a simulated clock.
	callCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	stResp, err := b.group.ClaimWork(callCtx, localPartID, localEpoch, stqueue.ClaimWorkReq{
		OwnerID:     req.OwnerID,
		Seq:         req.Seq,
		ClientID:    req.ClientID,
		MaxItems:    req.MaxItems,
		LeaseTTLMS:  leaseTTLMS,
		Provisional: req.Provisional,
		LookaheadMS: req.LookaheadMS,
		MaxWait:     req.Timeout,
		ShardID:     b.shardID,
	})
	if err != nil {
		if req.Timeout > 0 && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil &&
			!errors.Is(err, stqueue.ErrMutationOutcomeUnknown) &&
			!errors.Is(err, engine.ErrMutationOutcomeUnknown) &&
			!errors.Is(err, shard.ErrMutationOutcomeUnknown) {
			return ClaimWorkResp{}, nil
		}
		return ClaimWorkResp{}, err
	}
	return ClaimWorkResp{
		Pointer:        stResp.Pointer,
		Items:          stResp.Items,
		RemainingCount: stResp.RemainingCount,
		NextAtMS:       stResp.NextAtMS,
		Priority:       stResp.Priority,
	}, nil
}

// ClaimWorkNode delegates to the single local shard so callers targeting
// ClaimWorkNode work seamlessly against LocalBackend in tests and embedded mode.
func (b *LocalBackend) ClaimWorkNode(ctx context.Context, req ClaimWorkNodeReq) (ClaimWorkNodeResp, error) {
	if b.closed.Load() {
		return ClaimWorkNodeResp{}, stqueue.ErrClosed
	}
	if len(req.ShardIDs) > 0 && !slices.Contains(req.ShardIDs, b.shardID) {
		return ClaimWorkNodeResp{PrimaryShardCount: 0}, nil
	}
	resp, err := b.ClaimWork(ctx, ClaimWorkReq{
		MaxItems:    req.MaxItems,
		LookaheadMS: req.LookaheadMS,
		LeaseTTLMS:  req.LeaseTTLMS,
		Provisional: req.Provisional,
		OwnerID:     req.OwnerID,
		Seq:         req.Seq,
		ClientID:    req.ClientID,
		Timeout:     req.Timeout,
		ShardID:     b.shardID,
	})
	if err != nil {
		return ClaimWorkNodeResp{}, err
	}
	var winningShard uint32
	if len(resp.Items) > 0 {
		winningShard = b.shardID
	}
	return ClaimWorkNodeResp{
		ShardID:           winningShard,
		ClaimWorkResp:     resp,
		PrimaryShardCount: 1,
	}, nil
}

func (b *LocalBackend) ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	if b.closed.Load() {
		return stqueue.ClaimBatchResp{}, stqueue.ErrClosed
	}
	resp, err := b.group.ClaimBatch(ctx, localPartID, localEpoch, queueengine.ClaimBatchReq{
		Pointer:     req.Pointer,
		MaxItems:    req.MaxItems,
		LookaheadMS: req.LookaheadMS,
		LeaseTTLMS:  b.defaultLeaseTTLMS(req.Provisional, req.LeaseTTLMS),
		Provisional: req.Provisional,
		Sequential:  req.Sequential,
		ClientID:    req.ClientID,
	})
	if err != nil {
		return stqueue.ClaimBatchResp{}, err
	}
	nowMS := b.clk.NowMS()
	items := make([]stqueue.ClaimedItem, len(resp.Items))
	for i := range resp.Items {
		it := &resp.Items[i]
		waitMS := max(int64(0), nowMS-it.AtMS)
		items[i] = stqueue.ClaimedItem{
			Pointer:             it.Pointer,
			ItemID:              it.ItemID,
			ItemIDHash:          it.ItemKey,
			GroupID:             it.GroupID,
			AtMS:                it.AtMS,
			EnqueueLSN:          it.EnqueueSeq,
			Flags:               it.Flags,
			ConstraintKeys:      it.ConstraintKeys,
			Payload:             it.Payload,
			LeaseToken:          it.Token.Token,
			LogicalToken:        it.Token,
			LeaseExpiresAtMS:    it.LeaseExpiresAtMS,
			ClientID:            it.ClientID,
			Provisional:         it.Provisional,
			Attempt:             it.Attempt,
			ScavengeCount:       it.ScavengeCount,
			ProvisionalExpiries: it.ProvisionalExpiries,
			SystemLatencyMS:     waitMS,
			SojournLatencyMS:    waitMS,
		}
	}
	return stqueue.ClaimBatchResp{
		Items:          items,
		RemainingCount: resp.RemainingCount,
		NextAtMS:       resp.NextAtMS,
		Parked:         resp.Parked,
		WakeAtMS:       resp.WakeAtMS,
		RetrySelection: resp.RetrySelection,
	}, nil
}

func (b *LocalBackend) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	if b.closed.Load() {
		return 0, stqueue.ErrClosed
	}
	ttlMS := b.defaultLeaseTTLMS(false, req.LeaseTTLMS)
	expMS, _, err := b.group.ConfirmLeaseLogicalWire(ctx, localPartID, localEpoch, req.ItemIDHash, req.LeaseToken, req.LogicalToken, ttlMS, req.ClientID)
	return expMS, err
}

func (b *LocalBackend) ConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
	if b.closed.Load() {
		return stqueue.ConfirmLeaseBatchResp{}, stqueue.ErrClosed
	}
	return b.group.ConfirmLeaseBatch(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
	if b.closed.Load() {
		return 0, stqueue.ErrClosed
	}
	ttlMS := b.defaultLeaseTTLMS(false, req.NewLeaseTTLMS)
	expMS, _, err := b.group.ExtendLeaseLogicalWire(ctx, localPartID, localEpoch, req.ItemIDHash, req.LeaseToken, req.LogicalToken, ttlMS, req.ClientID, req.Confirm)
	return expMS, err
}

func (b *LocalBackend) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	_, err := b.group.AckLeaseLogicalWire(ctx, localPartID, localEpoch, req.ItemIDHash, req.LeaseToken, req.LogicalToken, req.ClientID, req.IdempotencyTTLMS)
	return err
}

func (b *LocalBackend) AckLeaseBatch(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
	if b.closed.Load() {
		return stqueue.AckLeaseBatchResp{}, stqueue.ErrClosed
	}
	return b.group.AckLeaseBatch(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) CommitLease(ctx context.Context, req stqueue.CommitLeaseReq) ([]stqueue.EnqueueResp, error) {
	if b.closed.Load() {
		return nil, stqueue.ErrClosed
	}
	resps, _, err := b.group.CommitLeaseLogicalWire(ctx, localPartID, localEpoch, req, req.Ack.LeaseToken, req.Ack.LogicalToken)
	return resps, err
}

func (b *LocalBackend) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.UnclaimAndPark(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) Requeue(ctx context.Context, req stqueue.RequeueReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	_, err := b.group.RequeueLogicalWire(ctx, localPartID, localEpoch, req, req.LeaseToken, req.LogicalToken)
	return err
}

func (b *LocalBackend) CancelItem(ctx context.Context, req stqueue.CancelItemReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.CancelItem(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) CancelPointer(ctx context.Context, ptr stqueue.PointerKey) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.CancelPointer(ctx, localPartID, localEpoch, ptr)
}

func (b *LocalBackend) CancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.CancelGroup(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) BulkCancel(ctx context.Context, req stqueue.BulkCancelReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.BulkCancel(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.ParkBucket(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) WakeGroup(ctx context.Context, req stqueue.WakeGroupReq) error {
	if b.closed.Load() {
		return stqueue.ErrClosed
	}
	return b.group.WakeGroup(ctx, localPartID, localEpoch, req)
}

func (b *LocalBackend) Scavenge(ctx context.Context, req stqueue.ScavengeReq) (stqueue.ScavengeResp, error) {
	if b.closed.Load() {
		return stqueue.ScavengeResp{}, stqueue.ErrClosed
	}
	resp, err := b.group.Scavenge(ctx, localPartID, localEpoch, req)
	if err == nil && resp.ProvisionalRequeued > 0 {
		b.hub.ReleaseExpiredDeferrals(b.clk.NowMS())
	}
	return resp, err
}

func (b *LocalBackend) ItemsByGroup(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error) {
	if b.closed.Load() {
		return stqueue.ItemsByGroupResp{}, stqueue.ErrClosed
	}
	return b.group.ItemsByGroup(ctx, localPartID, localEpoch, req.GroupID)
}

func (b *LocalBackend) Stats(ctx context.Context) (stqueue.QueueStats, error) {
	if b.closed.Load() {
		return stqueue.QueueStats{}, stqueue.ErrClosed
	}
	return b.group.Stats(ctx, localPartID, localEpoch)
}

func (b *LocalBackend) GroupSketches(ctx context.Context, groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool, error) {
	if b.closed.Load() {
		return stqueue.GroupSketchesSnapshot{}, false, stqueue.ErrClosed
	}
	return b.group.GroupSketches(ctx, localPartID, localEpoch, groupScope)
}

func (b *LocalBackend) TelemetrySnapshot(ctx context.Context, nowMS int64, opts stqueue.TopKOptions) (stqueue.TopKSnapshot, error) {
	if b.closed.Load() {
		return stqueue.TopKSnapshot{}, stqueue.ErrClosed
	}
	return b.group.TelemetrySnapshot(ctx, localPartID, localEpoch, nowMS, opts)
}

func (b *LocalBackend) ClientDeathStats(ctx context.Context) (stqueue.ClientDeathSnapshot, error) {
	if b.closed.Load() {
		return stqueue.ClientDeathSnapshot{}, stqueue.ErrClosed
	}
	return b.group.ClientDeathStats(ctx, localPartID, localEpoch)
}

func (b *LocalBackend) InspectBucket(ctx context.Context, ptr stqueue.PointerKey) (stqueue.BucketInspection, bool, error) {
	if b.closed.Load() {
		return stqueue.BucketInspection{}, false, stqueue.ErrClosed
	}
	return b.group.InspectBucket(ctx, localPartID, localEpoch, ptr)
}

func (b *LocalBackend) InspectItem(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error) {
	if b.closed.Load() {
		return stqueue.ItemInspection{}, stqueue.ErrClosed
	}
	return b.group.InspectItem(ctx, localPartID, localEpoch, req.ItemIDHash)
}

func (b *LocalBackend) Close() error {
	if !b.closed.CompareAndSwap(false, true) {
		return nil
	}
	b.stopOnce.Do(func() {
		if b.stopCancel != nil {
			b.stopCancel()
		}
		close(b.stopCh)
	})
	if b.hub != nil {
		b.hub.ClearPriorityResolvers()
		b.hub.Close()
	}
	b.wg.Wait()

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if b.wal != nil {
		recordErr(b.wal.Flush())
	}
	if b.group != nil {
		recordErr(b.group.Close())
	}
	if b.walCoord != nil {
		recordErr(b.walCoord.Close())
	}
	if b.wal != nil {
		recordErr(b.wal.Close())
	}
	if b.pool != nil {
		recordErr(b.pool.Close())
	}
	if b.memPool != nil {
		recordErr(b.memPool.Close())
	}
	if b.arenaBudget != nil {
		b.arenaBudget.Close()
	}
	if b.readPool != nil {
		b.readPool.Close()
	}
	if b.coldIOPool != nil {
		b.coldIOPool.Close()
	}
	if b.coldFDCache != nil {
		b.coldFDCache.Close()
	}
	return firstErr
}
