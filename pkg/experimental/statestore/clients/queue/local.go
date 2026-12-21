package queueclient

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// LocalBackend leases and stores queue items in the current process.  it owns
// the ready bucket scheduler and the background work that returns expired leases
// to the queue.  with a data directory, it recovers the queue from disk.
type LocalBackend struct {
	clk   sys.Clock
	opts  LocalOptions
	hub   *queueengine.ReadyHub
	table *queueengine.Table

	// these resources are set when the queue uses a data directory.
	shard    *queueengine.Shard
	cold     *coldqueue.ODirectFIFOWheelStore
	coldIdx  *queueengine.PebbleColdIndex
	wal      *wal.WAL
	walCoord *wal.NodeWALCoordinator
	localLog *queueengine.LocalLog

	stopOnce sync.Once
	stopCh   chan struct{}
	wg       sync.WaitGroup
	closed   atomic.Bool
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
	VShard                           coldqueue.VShardID
	WALDelay                         time.Duration
	// FinalizePoolMaxBytes caps the dedicated 64-byte off-heap finalize slab
	// pool (0 = DefaultFinalizePoolMaxBytes (16 MiB), < 0 = unlimited).
	// Overridden by TableOptions.FinalizePoolMaxBytes when non-zero.
	FinalizePoolMaxBytes   int64
	DisableColdRunEviction bool
	ColdRunEvictBatchSize  int
	TableOptions           *queueengine.TableOptions
}

// OpenLocal opens an in-memory queue when dir is empty.  with a directory, it
// opens or recovers a queue with a WAL and cold storage.  set Clock and a
// positive MaintenanceInterval before opening the queue.
func OpenLocal(ctx context.Context, dir string, o LocalOptions) (*LocalBackend, error) {
	if ctx == nil {
		ctx = context.Background()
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
	opened := false
	defer func() {
		if !opened {
			hub.ClearPriorityResolvers()
			hub.Close()
		}
	}()
	lb := &LocalBackend{
		clk:    o.Clock,
		opts:   o,
		hub:    hub,
		stopCh: make(chan struct{}),
	}

	if dir == "" {
		ll := queueengine.NewLocalLog()
		tOpts := queueengine.TableOptions{
			VShard:                  o.VShard,
			Log:                     ll,
			Clock:                   o.Clock,
			Observer:                hub,
			DefaultProvisionalTTLMS: o.ProvisionalLeaseTTL.Milliseconds(),
			DefaultLeaseTTLMS:       o.LeaseTTL.Milliseconds(),
			FinalizePoolMaxBytes:    o.FinalizePoolMaxBytes,
			DisableColdRunEviction:  o.DisableColdRunEviction,
			ColdRunEvictBatchSize:   o.ColdRunEvictBatchSize,
		}
		if o.TableOptions != nil {
			tOpts = *o.TableOptions
			tOpts.Log = ll
			tOpts.Clock = o.Clock
			tOpts.Observer = hub
			if tOpts.VShard == 0 {
				tOpts.VShard = o.VShard
			}
			if tOpts.DefaultProvisionalTTLMS <= 0 {
				tOpts.DefaultProvisionalTTLMS = o.ProvisionalLeaseTTL.Milliseconds()
			}
			if tOpts.DefaultLeaseTTLMS <= 0 {
				tOpts.DefaultLeaseTTLMS = o.LeaseTTL.Milliseconds()
			}
			if tOpts.FinalizePoolMaxBytes == 0 {
				tOpts.FinalizePoolMaxBytes = o.FinalizePoolMaxBytes
			}
			if !tOpts.DisableColdRunEviction && o.DisableColdRunEviction {
				tOpts.DisableColdRunEviction = true
			}
			if tOpts.ColdRunEvictBatchSize == 0 {
				tOpts.ColdRunEvictBatchSize = o.ColdRunEvictBatchSize
			}
		}
		tbl, err := queueengine.NewTable(tOpts)
		if err != nil {
			return nil, fmt.Errorf("ssqueue: open in-memory table: %w", err)
		}
		ll.BindTable(tbl)
		lb.localLog = ll
		lb.table = tbl
	} else {
		walFS, err := sys.NewOSFileStore(filepath.Join(dir, "wal"))
		if err != nil {
			return nil, fmt.Errorf("ssqueue: open wal dir: %w", err)
		}
		coldFS, err := sys.NewOSFileStore(filepath.Join(dir, "cold"))
		if err != nil {
			return nil, fmt.Errorf("ssqueue: open cold dir: %w", err)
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
			return nil, fmt.Errorf("ssqueue: open wal: %w", err)
		}
		coord := wal.NewNodeWALCoordinator(w, o.Clock)
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:     coldFS,
			Clock:  o.Clock,
			SyncIO: true,
		})
		if err != nil {
			_ = coord.Close()
			_ = w.Close()
			return nil, fmt.Errorf("ssqueue: open coldqueue: %w", err)
		}
		coldIdx, err := queueengine.OpenPebbleColdIndex(queueengine.PebbleColdIndexOptions{
			Dir: filepath.Join(dir, "coldidx"),
		})
		if err != nil {
			_ = cold.Close()
			_ = coord.Close()
			_ = w.Close()
			return nil, fmt.Errorf("ssqueue: open cold index: %w", err)
		}

		shOpts := queueengine.ShardOptions{
			ShardID:                 o.ShardID,
			VShard:                  o.VShard,
			WAL:                     w,
			WALCoord:                coord,
			Cold:                    cold,
			ColdIndex:               coldIdx,
			Clock:                   o.Clock,
			Observer:                hub,
			AutoPersistInWAL:        true,
			DefaultProvisionalTTLMS: o.ProvisionalLeaseTTL.Milliseconds(),
			DefaultLeaseTTLMS:       o.LeaseTTL.Milliseconds(),
			FinalizePoolMaxBytes:    o.FinalizePoolMaxBytes,
			DisableColdRunEviction:  o.DisableColdRunEviction,
			ColdRunEvictBatchSize:   o.ColdRunEvictBatchSize,
		}
		if o.TableOptions != nil {
			shOpts.OverlayBytes = o.TableOptions.OverlayBytes
			shOpts.MaxHotDRAMBytes = o.TableOptions.MaxHotDRAMBytes
			shOpts.ArenaMaxBytes = o.TableOptions.ArenaMaxBytes
			if o.TableOptions.FinalizePoolMaxBytes != 0 {
				shOpts.FinalizePoolMaxBytes = o.TableOptions.FinalizePoolMaxBytes
			}
			if o.TableOptions.DisableColdRunEviction {
				shOpts.DisableColdRunEviction = true
			}
			if o.TableOptions.ColdRunEvictBatchSize != 0 {
				shOpts.ColdRunEvictBatchSize = o.TableOptions.ColdRunEvictBatchSize
			}
			shOpts.MaxKHot = o.TableOptions.MaxKHot
			shOpts.MinKHot = o.TableOptions.MinKHot
			shOpts.AllowZeroMinKHot = o.TableOptions.AllowZeroMinKHot
			shOpts.L0SlotMaxBytes = o.TableOptions.L0SlotMaxBytes
			shOpts.MaxParkTTLMS = o.TableOptions.MaxParkTTLMS
			shOpts.PoisonOnFree = o.TableOptions.PoisonOnFree
		}
		sh, err := queueengine.OpenShard(ctx, shOpts)
		if err != nil {
			_ = coldIdx.Close()
			_ = cold.Close()
			_ = coord.Close()
			_ = w.Close()
			return nil, fmt.Errorf("ssqueue: open statestore shard: %w", err)
		}
		lb.wal = w
		lb.walCoord = coord
		lb.cold = cold
		lb.coldIdx = coldIdx
		lb.shard = sh
		lb.table = sh.Table()
	}

	// register the ready buckets before workers start so they can claim
	// recovered work without waiting for an enqueue.
	if err := lb.table.SyncReadyHubErr(hub); err != nil {
		if lb.shard != nil {
			_ = lb.shard.Close()
		} else if lb.table != nil {
			_ = lb.table.Close()
		}
		if lb.coldIdx != nil {
			_ = lb.coldIdx.Close()
		}
		if lb.cold != nil {
			_ = lb.cold.Close()
		}
		if lb.walCoord != nil {
			_ = lb.walCoord.Close()
		}
		if lb.wal != nil {
			_ = lb.wal.Close()
		}
		return nil, fmt.Errorf("ssqueue: sync ready hub: %w", err)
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
			_, _ = b.table.PromoteDue(context.Background(), nowMS)
			_, _ = b.table.UnparkExpiredLimit(context.Background(), nowMS, 4096)
			_, _ = b.table.Scavenge(context.Background(), stqueue.ScavengeReq{MaxItems: 128})
			// the reconcile tick repairs runs whose tracker state disagrees with
			// the table.  without it a run with an uncounted job keeps its
			// finalize job retrying, and a lost finalize job is never enqueued.
			_, _ = b.table.ReconcileRunTrackerTick(context.Background(), nowMS)
			if b.shard != nil {
				_, _ = b.shard.MaintainCold(context.Background(), nowMS, 0)
			} else if b.table != nil {
				_, _ = b.table.MaintainCold(context.Background(), nowMS, 0, 0)
			}
			b.hub.ReleaseExpiredDeferrals(nowMS)
		}
	}
}

// PromoteDue immediately promotes any due L0/cold timer wheel items at the
// current clock timestamp.
func (b *LocalBackend) PromoteDue(ctx context.Context) (int, error) {
	if b.closed.Load() {
		return 0, stqueue.ErrClosed
	}
	return b.table.PromoteDue(ctx, b.clk.NowMS())
}

// UnparkExpired immediately unparks any pointers whose park deadline has
// elapsed at the current clock timestamp.
func (b *LocalBackend) UnparkExpired(ctx context.Context) (int, error) {
	if b.closed.Load() {
		return 0, stqueue.ErrClosed
	}
	return b.table.UnparkExpired(ctx, b.clk.NowMS())
}

// FlushAndCheckpoint flushes WAL commits and writes a durable 0x13 checkpoint
// when backed by a durable statestore shard. Returns (0, nil) in memory mode.
func (b *LocalBackend) FlushAndCheckpoint(ctx context.Context) (uint64, error) {
	if b.closed.Load() {
		return 0, stqueue.ErrClosed
	}
	if b.shard == nil {
		return 0, nil
	}
	if committed := b.shard.CommittedLSN(); committed > b.shard.PersistedCommittedLSN() {
		if err := b.shard.PersistCommit(committed); err != nil {
			return 0, err
		}
	}
	return b.shard.FlushAndCheckpoint(ctx)
}

// ReadyHub exposes the underlying *queueengine.ReadyHub for white-box diagnostics and tests.
func (b *LocalBackend) ReadyHub() *queueengine.ReadyHub {
	return b.hub
}

// ShardID identifies the local queue even when it has no WAL shard.
func (b *LocalBackend) ShardID() uint32 {
	return b.opts.ShardID
}

// Table exposes the underlying *queueengine.Table.
func (b *LocalBackend) Table() *queueengine.Table {
	return b.table
}

// Shard exposes the underlying durable *queueengine.Shard (nil in memory mode).
func (b *LocalBackend) Shard() *queueengine.Shard {
	return b.shard
}

func (b *LocalBackend) Enqueue(ctx context.Context, req stqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
	return b.table.Enqueue(ctx, req)
}

func (b *LocalBackend) SetScopePriority(ctx context.Context, req stqueue.SetScopePriorityReq) error {
	return b.table.SetScopePriority(ctx, req)
}

func (b *LocalBackend) PauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	return b.table.PauseScope(ctx, req)
}

func (b *LocalBackend) UnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	return b.table.UnpauseScope(ctx, req)
}

func (b *LocalBackend) IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	return b.table.IsScopePaused(level, scopeID), nil
}

func (b *LocalBackend) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if b.shard != nil {
		return b.shard.GetItemByReq(ctx, req)
	}
	return b.table.GetItemByReq(ctx, req)
}

func (b *LocalBackend) PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
	items, err := b.table.PeekPointer(ctx, req)
	if err != nil {
		return stqueue.PeekPointerResp{}, err
	}
	return stqueue.PeekPointerResp{Items: items}, nil
}

func (b *LocalBackend) ScopeStats(ctx context.Context, scope stqueue.ScopePath, level uint8) (stqueue.ScopeStatsResp, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return stqueue.ScopeStatsResp{}, err
		}
	}
	return b.table.ScopeStatsErr(scope, level)
}

func (b *LocalBackend) ListPointers(ctx context.Context, scope stqueue.ScopePath, level uint8) ([]stqueue.PointerSummary, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return b.table.ListPointersErr(scope, level)
}

func (b *LocalBackend) ReadyPointers(ctx context.Context) ([]stqueue.ReadyEvent, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return b.table.ReadyPointersErr()
}

func (b *LocalBackend) MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	return b.table.MutateItemByID(ctx, req)
}

func (b *LocalBackend) GetSingleton(ctx context.Context, scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return [16]byte{}, false, err
		}
	}
	return b.table.GetSingletonRunID(scopeL4, keyHash)
}

func (b *LocalBackend) ReleaseSingleton(ctx context.Context, req stqueue.ReleaseSingletonReq) ([16]byte, bool, error) {
	return b.table.ReleaseSingleton(ctx, req)
}

func (b *LocalBackend) InspectRun(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return stqueue.InspectRunResp{}, err
		}
	}
	if b.closed.Load() {
		return stqueue.InspectRunResp{}, stqueue.ErrClosed
	}
	if b.shard != nil {
		var resp stqueue.InspectRunResp
		err := b.shard.WithTable(func(tbl *queueengine.Table) error {
			var inspErr error
			resp, inspErr = tbl.InspectTrackedRun(scopeL4, groupID)
			return inspErr
		})
		if err != nil {
			return stqueue.InspectRunResp{}, err
		}
		return resp, nil
	}
	return b.table.InspectTrackedRun(scopeL4, groupID)
}

func (b *LocalBackend) ClaimWork(ctx context.Context, req ClaimWorkReq) (ClaimWorkResp, error) {
	if b.closed.Load() {
		return ClaimWorkResp{}, stqueue.ErrClosed
	}

	// use a wall clock for the timeout so ClaimWork returns even when a test
	// pauses the queue clock.
	var wallAbortCh <-chan struct{}
	if req.Timeout > 0 {
		ch := make(chan struct{})
		wallAbortCh = ch
		wallTimer := time.AfterFunc(req.Timeout, func() { close(ch) })
		defer wallTimer.Stop()
	}

	var hasMatPending func() bool
	if b.shard != nil {
		hasMatPending = b.shard.HasMaterializablePendingFinalizes
	} else {
		hasMatPending = b.table.HasMaterializablePendingFinalizes
	}
	deps := queueengine.ClaimWorkDeps{
		Clock: b.clk,
		Hub:   b.hub,
		WithTable: func(fn func(*queueengine.Table) error) error {
			if b.shard != nil {
				return b.shard.WithTable(fn)
			}
			return fn(b.table)
		},
		HasMaterializablePendingFinalizes: hasMatPending,
		Margin:                            -1, // local in-process call needs no network reply margin
		WallAbortCh:                       wallAbortCh,
	}
	if req.Timeout > stqueue.MaxClaimWorkParkSlice {
		deps.MaxParkSlice = req.Timeout
	}

	stResp, err := queueengine.RunClaimWork(ctx, deps, stqueue.ClaimWorkReq{
		OwnerID:     req.OwnerID,
		Seq:         req.Seq,
		ClientID:    req.ClientID,
		MaxItems:    req.MaxItems,
		LeaseTTLMS:  req.LeaseTTLMS,
		Provisional: req.Provisional,
		LookaheadMS: req.LookaheadMS,
		MaxWait:     req.Timeout,
		ShardID:     req.ShardID,
	})
	if err != nil {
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
	if len(req.ShardIDs) > 0 && !slices.Contains(req.ShardIDs, b.opts.ShardID) {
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
		ShardID:     b.opts.ShardID,
	})
	if err != nil {
		return ClaimWorkNodeResp{}, err
	}
	var winningShard uint32
	if len(resp.Items) > 0 {
		winningShard = b.opts.ShardID
	}
	return ClaimWorkNodeResp{
		ShardID:           winningShard,
		ClaimWorkResp:     resp,
		PrimaryShardCount: 1,
	}, nil
}

func (b *LocalBackend) ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	return b.table.ClaimBatch(ctx, req)
}

func (b *LocalBackend) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	return b.table.ConfirmLeaseWithExpiry(ctx, req)
}

func (b *LocalBackend) ConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
	return b.table.ConfirmLeaseBatch(ctx, req)
}

func (b *LocalBackend) ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
	return b.table.ExtendLeaseWithExpiry(ctx, req)
}

func (b *LocalBackend) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	return b.table.AckLease(ctx, req)
}

func (b *LocalBackend) AckLeaseBatch(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
	return b.table.AckLeaseBatch(ctx, req)
}

func (b *LocalBackend) CommitLease(ctx context.Context, req stqueue.CommitLeaseReq) ([]stqueue.EnqueueResp, error) {
	return b.table.CommitLease(ctx, req)
}

func (b *LocalBackend) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	return b.table.UnclaimAndPark(ctx, req)
}

func (b *LocalBackend) Requeue(ctx context.Context, req stqueue.RequeueReq) error {
	return b.table.Requeue(ctx, req)
}

func (b *LocalBackend) CancelItem(ctx context.Context, req stqueue.CancelItemReq) error {
	return b.table.CancelItem(ctx, req)
}

func (b *LocalBackend) CancelPointer(ctx context.Context, ptr stqueue.PointerKey) error {
	return b.table.CancelPointer(ctx, ptr)
}

func (b *LocalBackend) CancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error {
	return b.table.CancelGroup(ctx, req)
}

func (b *LocalBackend) BulkCancel(ctx context.Context, req stqueue.BulkCancelReq) error {
	return b.table.BulkCancel(ctx, req)
}

func (b *LocalBackend) ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error {
	return b.table.ParkBucket(ctx, req)
}

func (b *LocalBackend) WakeGroup(ctx context.Context, req stqueue.WakeGroupReq) error {
	return b.table.WakeGroup(ctx, req)
}

func (b *LocalBackend) Scavenge(ctx context.Context, req stqueue.ScavengeReq) (stqueue.ScavengeResp, error) {
	resp, err := b.table.Scavenge(ctx, req)
	if err == nil && resp.ProvisionalRequeued > 0 {
		b.hub.ReleaseExpiredDeferrals(b.clk.NowMS())
	}
	return resp, err
}

func (b *LocalBackend) ItemsByGroup(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error) {
	return b.table.ItemsByGroup(ctx, req.GroupID)
}

func (b *LocalBackend) Stats(ctx context.Context) (stqueue.QueueStats, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return stqueue.QueueStats{}, err
		}
	}
	return b.table.Stats(), nil
}

func (b *LocalBackend) GroupSketches(ctx context.Context, groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return stqueue.GroupSketchesSnapshot{}, false, err
		}
	}
	snap, ok := b.table.GroupSketches(groupScope)
	return snap, ok, nil
}

func (b *LocalBackend) TelemetrySnapshot(ctx context.Context, nowMS int64, opts stqueue.TopKOptions) (stqueue.TopKSnapshot, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return stqueue.TopKSnapshot{}, err
		}
	}
	return b.table.TelemetrySnapshot(nowMS, opts), nil
}

func (b *LocalBackend) ClientDeathStats(ctx context.Context) (stqueue.ClientDeathSnapshot, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return stqueue.ClientDeathSnapshot{}, err
		}
	}
	return b.table.ClientDeathStats(), nil
}

func (b *LocalBackend) InspectBucket(ctx context.Context, ptr stqueue.PointerKey) (stqueue.BucketInspection, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return stqueue.BucketInspection{}, false, err
		}
	}
	if b.shard != nil {
		insp, ok := b.shard.InspectBucket(ptr)
		return insp, ok, nil
	}
	insp, ok := b.table.InspectBucket(ptr)
	return insp, ok, nil
}

func (b *LocalBackend) InspectItem(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error) {
	if b.shard != nil {
		return b.shard.InspectItemByReq(ctx, req)
	}
	return b.table.InspectItemByReq(ctx, req)
}

func (b *LocalBackend) Close() error {
	if !b.closed.CompareAndSwap(false, true) {
		return nil
	}
	b.stopOnce.Do(func() {
		close(b.stopCh)
	})
	b.hub.ClearPriorityResolvers()
	b.hub.Close()
	b.wg.Wait()

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if b.shard != nil {
		if b.wal != nil {
			recordErr(b.wal.Flush())
		}
		recordErr(b.shard.Close())
		if b.coldIdx != nil {
			recordErr(b.coldIdx.Close())
		}
		if b.cold != nil {
			recordErr(b.cold.Close())
		}
		if b.walCoord != nil {
			recordErr(b.walCoord.Close())
		}
		if b.wal != nil {
			recordErr(b.wal.Close())
		}
	} else if b.table != nil {
		recordErr(b.table.Close())
	}
	return firstErr
}
