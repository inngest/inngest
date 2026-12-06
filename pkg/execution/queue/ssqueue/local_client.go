package ssqueue

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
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
			_ = w.Close()
			return nil, fmt.Errorf("ssqueue: open coldqueue: %w", err)
		}
		coldIdx, err := stqueue.OpenPebbleColdIndex(stqueue.PebbleColdIndexOptions{
			Dir: filepath.Join(dir, "coldidx"),
		})
		if err != nil {
			_ = cold.Close()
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

func (b *LocalBackend) IsScopePaused(level uint8, scopeID [16]byte) bool {
	return b.table.IsScopePaused(level, scopeID)
}

func (b *LocalBackend) isPointerPaused(ptr stqueue.PointerKey) bool {
	return b.table.IsScopePaused(stqueue.ScopeLevelL4, ptr.Scope.L4) ||
		b.table.IsScopePaused(stqueue.ScopeLevelL3, ptr.Scope.L3) ||
		b.table.IsScopePaused(stqueue.ScopeLevelL2, ptr.Scope.L2) ||
		b.table.IsScopePaused(stqueue.ScopeLevelL1, ptr.Scope.L1)
}

func (b *LocalBackend) GetItem(ctx context.Context, itemIDHash stqueue.ItemKey) (stqueue.StoredItem, error) {
	return b.table.GetItem(ctx, itemIDHash)
}

func (b *LocalBackend) PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) ([]stqueue.StoredItem, error) {
	return b.table.PeekPointer(ctx, req)
}

func (b *LocalBackend) ScopeStats(scope stqueue.ScopePath, level uint8) stqueue.ScopeStatsResp {
	return b.table.ScopeStats(scope, level)
}

func (b *LocalBackend) ListPointers(scope stqueue.ScopePath, level uint8) []stqueue.PointerSummary {
	return b.table.ListPointers(scope, level)
}

func (b *LocalBackend) ReadyPointers() []stqueue.ReadyEvent {
	return b.table.ReadyPointers()
}

func (b *LocalBackend) MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	return b.table.MutateItemByID(ctx, req)
}

func (b *LocalBackend) ClaimWork(ctx context.Context, req ClaimWorkReq) (ClaimWorkResp, error) {
	if b.closed.Load() {
		return ClaimWorkResp{}, stqueue.ErrClosed
	}
	if req.MaxItems <= 0 {
		req.MaxItems = 1
	}

	deadlineMS := int64(0)
	var wallDeadline time.Time
	if req.Timeout > 0 {
		timeoutMS := req.Timeout.Milliseconds()
		if timeoutMS <= 0 {
			timeoutMS = 1
		}
		deadlineMS = b.clk.NowMS() + timeoutMS
		wallDeadline = time.Now().Add(req.Timeout)
	}

	attempts := 0
	finalCheck := false
	for {
		if err := ctx.Err(); err != nil {
			return ClaimWorkResp{}, err
		}
		if b.closed.Load() {
			return ClaimWorkResp{}, stqueue.ErrClosed
		}

		nowMS := b.clk.NowMS()
		expired := deadlineMS > 0 && (nowMS >= deadlineMS || (!wallDeadline.IsZero() && !time.Now().Before(wallDeadline)))
		if attempts > 0 && expired && !finalCheck {
			// Give the caller one last selection before returning empty on timeout
			// so work that arrived concurrently with deadline expiry is never missed.
			finalCheck = true
		}
		attempts++

		ptr, prio, nextWakeMS, snapVer, ok := b.hub.SelectNext(nowMS, req.LookaheadMS)
		if !ok {
			// Check if due L0, cold-wheel, or parked items can be promoted right now before parking.
			st := b.table.Stats()
			promoted := 0
			if st.L0ItemCount > 0 || st.ColdItemCount > 0 {
				n, _ := b.table.PromoteDue(ctx, nowMS)
				promoted += n
			}
			if st.ParkedPointerCount > 0 {
				n, _ := b.table.UnparkExpired(ctx, nowMS)
				promoted += n
			}
			if promoted > 0 {
				ptr, prio, nextWakeMS, snapVer, ok = b.hub.SelectNext(nowMS, req.LookaheadMS)
			}
		}

		if ok {
			if b.isPointerPaused(ptr) {
				b.hub.ParkIfVersion(ptr, 0, snapVer)
				if finalCheck {
					return ClaimWorkResp{}, nil
				}
				continue
			}
			resp, err := b.table.ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    req.MaxItems,
				LookaheadMS: req.LookaheadMS,
				LeaseTTLMS:  req.LeaseTTLMS,
				Provisional: req.Provisional,
				OwnerID:     req.OwnerID,
				ClientID:    req.ClientID,
			})
			if err != nil {
				return ClaimWorkResp{}, err
			}
			if len(resp.Items) > 0 {
				// If this claim left due work behind (either on ptr or on another
				// ready pointer), wake the next sleeping ClaimWork waiter so it
				// doesn't sleep its full timeout after an edge-triggered enqueue
				// with the same AtMS.
				if (resp.RemainingCount > 0 && !resp.Parked && !req.Provisional &&
					(resp.NextAtMS == 0 || resp.NextAtMS <= nowMS+req.LookaheadMS)) ||
					b.hub.HasDueWork(nowMS, req.LookaheadMS) {
					b.hub.WakeOne()
				}
				return ClaimWorkResp{
					Pointer:        ptr,
					Items:          resp.Items,
					RemainingCount: resp.RemainingCount,
					NextAtMS:       resp.NextAtMS,
					Priority:       prio,
				}, nil
			}
			// Pointer yielded 0 claimable items (e.g. race with cancel, L0-only,
			// sequential busy, or transient pendingClaims). Synchronize readyHub
			// using version-gated transitions so a stale ClaimBatch response can
			// never evict/park a concurrently re-readied pointer.
			if resp.Parked {
				b.hub.ParkIfVersion(ptr, resp.WakeAtMS, snapVer)
			} else if resp.RemainingCount == 0 || resp.NextAtMS == 0 {
				b.hub.EvictIfVersion(ptr, snapVer)
			} else if resp.NextAtMS > nowMS+req.LookaheadMS {
				b.hub.UpdateMinAtIfVersion(ptr, resp.NextAtMS, resp.RemainingCount, snapVer)
			} else if b.isPointerPaused(ptr) {
				b.hub.ParkIfVersion(ptr, 0, snapVer)
			} else {
				// Sequential pointer busy with in-progress item or transient
				// pendingClaims: defer briefly so ClaimWork never spins 100% CPU
				// while waking immediately on Table ReadyEvents.
				b.hub.DeferTransientIfVersion(ptr, nowMS+10, snapVer)
			}
			if finalCheck {
				return ClaimWorkResp{}, nil
			}
			continue
		}

		if finalCheck {
			return ClaimWorkResp{}, nil
		}

		// Nothing claimable right now: check remaining timeout.
		var waitDur time.Duration
		if deadlineMS > 0 {
			remMS := deadlineMS - nowMS
			if remMS <= 0 {
				return ClaimWorkResp{}, nil
			}
			waitDur = time.Duration(remMS) * time.Millisecond
		}
		var abortCh <-chan struct{}
		var wallTimer *time.Timer
		if !wallDeadline.IsZero() {
			remWall := time.Until(wallDeadline)
			if remWall <= 0 {
				finalCheck = true
				continue
			}
			ch := make(chan struct{})
			abortCh = ch
			wallTimer = time.AfterFunc(remWall, func() { close(ch) })
		}
		err := b.hub.WaitForReadyWithAbort(ctx, abortCh, req.LookaheadMS, nextWakeMS, waitDur)
		if wallTimer != nil {
			wallTimer.Stop()
		}
		if err != nil {
			if errors.Is(err, stqueue.ErrWaitTimeout) || errors.Is(err, stqueue.ErrWaitAborted) {
				if deadlineMS > 0 && (b.clk.NowMS() >= deadlineMS || (!wallDeadline.IsZero() && !time.Now().Before(wallDeadline))) {
					// Perform one final selection before returning empty on timeout.
					finalCheck = true
					continue
				}
				continue
			}
			return ClaimWorkResp{}, err
		}
	}
}

func (b *LocalBackend) ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	return b.table.ClaimBatch(ctx, req)
}

func (b *LocalBackend) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) error {
	return b.table.ConfirmLease(ctx, req)
}

func (b *LocalBackend) ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) error {
	return b.table.ExtendLease(ctx, req)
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

func (b *LocalBackend) ItemsByGroup(ctx context.Context, groupID [16]byte) (stqueue.ItemsByGroupResp, error) {
	return b.table.ItemsByGroup(ctx, groupID)
}

func (b *LocalBackend) Stats() stqueue.QueueStats {
	return b.table.Stats()
}

func (b *LocalBackend) GroupSketches(groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool) {
	return b.table.GroupSketches(groupScope)
}

func (b *LocalBackend) TelemetrySnapshot(nowMS int64, opts stqueue.TopKOptions) stqueue.TopKSnapshot {
	return b.table.TelemetrySnapshot(nowMS, opts)
}

func (b *LocalBackend) ClientDeathStats() stqueue.ClientDeathSnapshot {
	return b.table.ClientDeathStats()
}

func (b *LocalBackend) InspectBucket(ptr stqueue.PointerKey) (stqueue.BucketInspection, bool) {
	if b.shard != nil {
		return b.shard.InspectBucket(ptr)
	}
	return b.table.InspectBucket(ptr)
}

func (b *LocalBackend) InspectItem(ctx context.Context, itemIDHash stqueue.ItemKey) (stqueue.ItemInspection, error) {
	if b.shard != nil {
		return b.shard.InspectItem(ctx, itemIDHash)
	}
	return b.table.InspectItem(ctx, itemIDHash)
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
		if b.wal != nil {
			recordErr(b.wal.Close())
		}
	} else if b.table != nil {
		recordErr(b.table.Close())
	}
	return firstErr
}

