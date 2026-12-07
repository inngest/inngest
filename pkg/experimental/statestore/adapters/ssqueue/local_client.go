package ssqueue

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldqueue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// LocalBackend implements QueueClient in-process over either:
//   - a zero-disk in-memory *stqueue.Table + *stqueue.LocalLog (dir == ""), or
//   - a durable *stqueue.Shard backed by wal.WAL + coldqueue.ODirectFIFOWheelStore (dir != "").
//
// It owns an in-process *stqueue.ReadyHub (implementing stqueue.ReadyEventObserver) with
// Table-driven provisional awaitingConfirm deferrals, out-of-band hierarchical scope
// priorities, a 25% earliest-due / 75% scope-capped top-N weighted-priority
// selector, a FIFO idle waiter queue, and background leader maintenance.
type LocalBackend struct {
	clk   sys.Clock
	opts  options
	hub   *stqueue.ReadyHub
	table *stqueue.Table

	// Optional durable resources (non-nil when opened with dir != "").
	shard    *stqueue.Shard
	cold     *coldqueue.ODirectFIFOWheelStore
	coldIdx  *stqueue.PebbleColdIndex
	wal      *wal.WAL
	walCoord *wal.NodeWALCoordinator
	localLog *stqueue.LocalLog

	stopOnce sync.Once
	stopCh   chan struct{}
	wg       sync.WaitGroup
	closed   atomic.Bool
}

var _ QueueClient = (*LocalBackend)(nil)

// NewLocalBackend creates an in-process QueueClient. When dir == "", it runs
// purely in-memory with zero disk I/O; when dir != "", it opens a durable
// WAL + coldqueue statestore shard in dir and recovers any prior state.
func NewLocalBackend(ctx context.Context, dir string, opts ...Option) (*LocalBackend, error) {
	return newLocalBackendWithOptions(ctx, dir, applyOptions(opts))
}

func newLocalBackendWithOptions(ctx context.Context, dir string, o options) (*LocalBackend, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	hub := stqueue.NewReadyHub(o.clock, o.readySelectorTopN, o.readySelectorScopeCap)
	opened := false
	defer func() {
		if !opened {
			hub.Close()
		}
	}()
	lb := &LocalBackend{
		clk:    o.clock,
		opts:   o,
		hub:    hub,
		stopCh: make(chan struct{}),
	}

	if dir == "" {
		ll := stqueue.NewLocalLog()
		tOpts := stqueue.TableOptions{
			VShard:                  o.vshard,
			Log:                     ll,
			Clock:                   o.clock,
			Observer:                hub,
			DefaultProvisionalTTLMS: o.provisionalLeaseTTL.Milliseconds(),
			DefaultLeaseTTLMS:       o.leaseTTL.Milliseconds(),
		}
		if o.tableOptions != nil {
			tOpts = *o.tableOptions
			tOpts.Log = ll
			tOpts.Clock = o.clock
			tOpts.Observer = hub
			if tOpts.VShard == 0 {
				tOpts.VShard = o.vshard
			}
			if tOpts.DefaultProvisionalTTLMS <= 0 {
				tOpts.DefaultProvisionalTTLMS = o.provisionalLeaseTTL.Milliseconds()
			}
			if tOpts.DefaultLeaseTTLMS <= 0 {
				tOpts.DefaultLeaseTTLMS = o.leaseTTL.Milliseconds()
			}
		}
		tbl, err := stqueue.NewTable(tOpts)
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
			wal.WithClock(o.clock),
			wal.WithPerShardLSN(true),
		}
		if o.walDelay > 0 {
			walOpts = append(walOpts, wal.WithWALDelay(o.walDelay))
		}
		w, err := wal.Open(walFS, walOpts...)
		if err != nil {
			return nil, fmt.Errorf("ssqueue: open wal: %w", err)
		}
		coord := wal.NewNodeWALCoordinator(w, o.clock)
		cold, err := coldqueue.Open(coldqueue.Options{
			FS:     coldFS,
			Clock:  o.clock,
			SyncIO: true,
		})
		if err != nil {
			_ = coord.Close()
			_ = w.Close()
			return nil, fmt.Errorf("ssqueue: open coldqueue: %w", err)
		}
		coldIdx, err := stqueue.OpenPebbleColdIndex(stqueue.PebbleColdIndexOptions{
			Dir: filepath.Join(dir, "coldidx"),
		})
		if err != nil {
			_ = cold.Close()
			_ = coord.Close()
			_ = w.Close()
			return nil, fmt.Errorf("ssqueue: open cold index: %w", err)
		}

		shOpts := stqueue.ShardOptions{
			ShardID:                 o.shardID,
			VShard:                  o.vshard,
			WAL:                     w,
			WALCoord:                coord,
			Cold:                    cold,
			ColdIndex:               coldIdx,
			Clock:                   o.clock,
			Observer:                hub,
			AutoPersistInWAL:        true,
			DefaultProvisionalTTLMS: o.provisionalLeaseTTL.Milliseconds(),
			DefaultLeaseTTLMS:       o.leaseTTL.Milliseconds(),
		}
		if o.tableOptions != nil {
			shOpts.OverlayBytes = o.tableOptions.OverlayBytes
			shOpts.MaxHotDRAMBytes = o.tableOptions.MaxHotDRAMBytes
			shOpts.ArenaMaxBytes = o.tableOptions.ArenaMaxBytes
			shOpts.MaxKHot = o.tableOptions.MaxKHot
			shOpts.MinKHot = o.tableOptions.MinKHot
			shOpts.L0SlotMaxBytes = o.tableOptions.L0SlotMaxBytes
			shOpts.MaxParkTTLMS = o.tableOptions.MaxParkTTLMS
			shOpts.PoisonOnFree = o.tableOptions.PoisonOnFree
		}
		sh, err := stqueue.OpenShard(ctx, shOpts)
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

	// Atomically bind ReadyHub to Table's replicated scopeControl and seed all
	// recovered ready pointers (excluding paused/parked scopes).
	lb.table.SyncReadyHub(hub)

	lb.wg.Add(1)
	go lb.maintenanceLoop()

	opened = true
	return lb, nil
}

func (b *LocalBackend) maintenanceLoop() {
	defer b.wg.Done()
	tick := time.NewTicker(b.opts.maintenanceInterval)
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
			_, _ = b.table.UnparkExpired(context.Background(), nowMS)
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

// ReadyHub exposes the underlying *stqueue.ReadyHub for white-box diagnostics and tests.
func (b *LocalBackend) ReadyHub() *stqueue.ReadyHub {
	return b.hub
}

// Table exposes the underlying *stqueue.Table.
func (b *LocalBackend) Table() *stqueue.Table {
	return b.table
}

// Shard exposes the underlying durable *stqueue.Shard (nil in memory mode).
func (b *LocalBackend) Shard() *stqueue.Shard {
	return b.shard
}

func (b *LocalBackend) Enqueue(ctx context.Context, req EnqueueReq) (stqueue.EnqueueResp, error) {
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
	return b.table.ScopeStats(scope, level), nil
}

func (b *LocalBackend) ListPointers(ctx context.Context, scope stqueue.ScopePath, level uint8) ([]stqueue.PointerSummary, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return b.table.ListPointers(scope, level), nil
}

func (b *LocalBackend) ReadyPointers(ctx context.Context) ([]stqueue.ReadyEvent, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return b.table.ReadyPointers(), nil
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
	gid, found := b.table.GetSingletonRunID(scopeL4, keyHash)
	return gid, found, nil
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
		err := b.shard.WithTable(func(tbl *stqueue.Table) error {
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

	// Guard frozen-SimClock local tests with a wall-clock safety abort so
	// ClaimWork exits promptly once req.Timeout elapses even if b.clk is paused.
	var wallAbortCh <-chan struct{}
	if req.Timeout > 0 {
		ch := make(chan struct{})
		wallAbortCh = ch
		wallTimer := time.AfterFunc(req.Timeout, func() { close(ch) })
		defer wallTimer.Stop()
	}

	deps := stqueue.ClaimWorkDeps{
		Clock: b.clk,
		Hub:   b.hub,
		WithTable: func(fn func(*stqueue.Table) error) error {
			if b.shard != nil {
				return b.shard.WithTable(fn)
			}
			return fn(b.table)
		},
		Margin:      -1, // local in-process call needs no network reply margin
		WallAbortCh: wallAbortCh,
	}
	if req.Timeout > stqueue.MaxClaimWorkParkSlice {
		deps.MaxParkSlice = req.Timeout
	}

	stResp, err := stqueue.RunClaimWork(ctx, deps, stqueue.ClaimWorkReq{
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

func (b *LocalBackend) ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	return b.table.ClaimBatch(ctx, req)
}

func (b *LocalBackend) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	return b.table.ConfirmLeaseWithExpiry(ctx, req)
}

func (b *LocalBackend) ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
	return b.table.ExtendLeaseWithExpiry(ctx, req)
}

func (b *LocalBackend) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	return b.table.AckLease(ctx, req)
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
