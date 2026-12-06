package ssqueue

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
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
// It owns an in-process readyHub (implementing stqueue.ReadyEventObserver) with
// Table-driven provisional awaitingConfirm deferrals, out-of-band hierarchical scope
// priorities, a 25% earliest-due / 75% scope-capped top-N weighted-priority
// selector, a FIFO idle waiter queue, and background leader maintenance.
type LocalBackend struct {
	clk   sys.Clock
	opts  options
	hub   *readyHub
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

	hub := newReadyHub(o.readySelectorTopN, o.readySelectorScopeCap)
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

	// Bind readyHub directly to the replicated scopeControl inside Table and
	// seed all recovered ready pointers (excluding paused/parked scopes).
	hub.SetPriorityResolver(lb.table.ResolvePriority)
	hub.SyncReady(lb.table.ReadyPointers())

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

// ReadyHub exposes the underlying readyHub for white-box diagnostics and tests.
func (b *LocalBackend) ReadyHub() *readyHub {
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
		if err := b.hub.WaitForReady(ctx, req.LookaheadMS, nextWakeMS, waitDur, b.clk); err != nil {
			if errors.Is(err, errWaitTimeout) {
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

// -----------------------------------------------------------------------------
// readyHub: push-based pointer readiness, awaitingConfirm deferral, hierarchical
// scopePriority, 25/75 weighted-priority selector, and FIFO waiter queue.
// -----------------------------------------------------------------------------

var errWaitTimeout = errors.New("ssqueue: readyHub wait timeout")

type readyEntry struct {
	ptr               stqueue.PointerKey
	routeHash         uint64
	minAtMS           int64
	count             int64
	priority          uint16
	awaitingConfirm   bool
	confirmDeadlineMS int64
	ver               uint64
	heapIdx           int // index in owning l4ReadyGroup.ptrs (-1 if not in heap)
	deferredIdx       int // index in readyHub.deferredHeap (-1 if not in heap)
}

type readyMinHeap []*readyEntry

func (h readyMinHeap) Len() int { return len(h) }
func (h readyMinHeap) Less(i, j int) bool {
	if h[i].minAtMS != h[j].minAtMS {
		return h[i].minAtMS < h[j].minAtMS
	}
	return h[i].routeHash < h[j].routeHash
}
func (h readyMinHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}
func (h *readyMinHeap) Push(x any) {
	e := x.(*readyEntry)
	e.heapIdx = len(*h)
	*h = append(*h, e)
}
func (h *readyMinHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.heapIdx = -1
	*h = old[:n-1]
	return e
}

type l4ReadyGroup struct {
	l4      [16]byte
	ptrs    readyMinHeap // min-heap of selectable *readyEntry for this L4 scope
	minAtMS int64        // cached ptrs[0].minAtMS
	heapIdx int          // index in readyHub.scopeHeap (-1 if not in heap)
}

type l4ScopeHeap []*l4ReadyGroup

func (h l4ScopeHeap) Len() int { return len(h) }
func (h l4ScopeHeap) Less(i, j int) bool {
	if h[i].minAtMS != h[j].minAtMS {
		return h[i].minAtMS < h[j].minAtMS
	}
	return bytes.Compare(h[i].l4[:], h[j].l4[:]) < 0
}
func (h l4ScopeHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}
func (h *l4ScopeHeap) Push(x any) {
	g := x.(*l4ReadyGroup)
	g.heapIdx = len(*h)
	*h = append(*h, g)
}
func (h *l4ScopeHeap) Pop() any {
	old := *h
	n := len(old)
	g := old[n-1]
	old[n-1] = nil
	g.heapIdx = -1
	*h = old[:n-1]
	return g
}

type deferredEntryHeap []*readyEntry

func (h deferredEntryHeap) Len() int { return len(h) }
func (h deferredEntryHeap) Less(i, j int) bool {
	if h[i].confirmDeadlineMS != h[j].confirmDeadlineMS {
		return h[i].confirmDeadlineMS < h[j].confirmDeadlineMS
	}
	if h[i].routeHash != h[j].routeHash {
		return h[i].routeHash < h[j].routeHash
	}
	if h[i].ptr.BucketID != h[j].ptr.BucketID {
		return h[i].ptr.BucketID < h[j].ptr.BucketID
	}
	return h[i].ptr.KeyHash < h[j].ptr.KeyHash
}
func (h deferredEntryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].deferredIdx = i
	h[j].deferredIdx = j
}
func (h *deferredEntryHeap) Push(x any) {
	e := x.(*readyEntry)
	e.deferredIdx = len(*h)
	*h = append(*h, e)
}
func (h *deferredEntryHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.deferredIdx = -1
	*h = old[:n-1]
	return e
}

type scopeCandidate struct {
	group  *l4ReadyGroup
	weight uint64
}

type ptrCandidate struct {
	entry  *readyEntry
	weight uint16
}

type readyWaiter struct {
	ch   chan struct{}
	done bool
}

type readyHub struct {
	mu       sync.Mutex
	closed   bool
	topN     int
	scopeCap int

	ready           map[stqueue.PointerKey]*readyEntry
	deferred        map[stqueue.PointerKey]*readyEntry
	deferredHeap    deferredEntryHeap
	groups          map[[16]byte]*l4ReadyGroup
	scopeHeap       l4ScopeHeap
	selectableCount int
	waiters         []*readyWaiter

	// Reusable scratch buffers for zero-alloc SelectNext (guarded by mu).
	selectPoppedGroups []*l4ReadyGroup
	selectCandidates   []scopeCandidate
	selectPoppedPtrs   []ptrCandidate

	resolvePriority func(stqueue.PointerKey) uint16

	nextVer   uint64
	selectSeq uint64
	rng       *rand.Rand
}

var (
	_ stqueue.ReadyObserver      = (*readyHub)(nil)
	_ stqueue.ReadyEventObserver = (*readyHub)(nil)
)

func newReadyHub(topN, scopeCap int) *readyHub {
	if topN <= 0 {
		topN = defaultReadySelectorTopN
	}
	if scopeCap <= 0 {
		scopeCap = defaultReadySelectorScopeCap
	}
	return &readyHub{
		topN:               topN,
		scopeCap:           scopeCap,
		ready:              make(map[stqueue.PointerKey]*readyEntry),
		deferred:           make(map[stqueue.PointerKey]*readyEntry),
		groups:             make(map[[16]byte]*l4ReadyGroup),
		selectPoppedGroups: make([]*l4ReadyGroup, 0, topN),
		selectCandidates:   make([]scopeCandidate, 0, topN),
		selectPoppedPtrs:   make([]ptrCandidate, 0, scopeCap),
		rng:                rand.New(rand.NewPCG(0x5eed1234, 0x9e3779b9)),
	}
}

func (h *readyHub) pushSelectableLocked(e *readyEntry) {
	if e.heapIdx >= 0 {
		h.fixSelectableLocked(e)
		return
	}
	l4 := e.ptr.Scope.L4
	g, ok := h.groups[l4]
	if !ok {
		g = &l4ReadyGroup{
			l4:      l4,
			minAtMS: e.minAtMS,
			heapIdx: -1,
		}
		h.groups[l4] = g
		heap.Push(&g.ptrs, e)
		heap.Push(&h.scopeHeap, g)
		h.selectableCount++
		return
	}
	heap.Push(&g.ptrs, e)
	h.selectableCount++
	if newMin := g.ptrs[0].minAtMS; newMin != g.minAtMS {
		g.minAtMS = newMin
		heap.Fix(&h.scopeHeap, g.heapIdx)
	}
}

func (h *readyHub) fixSelectableLocked(e *readyEntry) {
	if e.heapIdx < 0 {
		return
	}
	g := h.groups[e.ptr.Scope.L4]
	if g == nil {
		return
	}
	heap.Fix(&g.ptrs, e.heapIdx)
	if newMin := g.ptrs[0].minAtMS; newMin != g.minAtMS {
		g.minAtMS = newMin
		heap.Fix(&h.scopeHeap, g.heapIdx)
	}
}

func (h *readyHub) removeSelectableLocked(e *readyEntry) {
	if e.heapIdx < 0 {
		return
	}
	g := h.groups[e.ptr.Scope.L4]
	if g == nil {
		e.heapIdx = -1
		return
	}
	heap.Remove(&g.ptrs, e.heapIdx)
	h.selectableCount--
	if len(g.ptrs) == 0 {
		if g.heapIdx >= 0 {
			heap.Remove(&h.scopeHeap, g.heapIdx)
		}
		delete(h.groups, g.l4)
		return
	}
	if newMin := g.ptrs[0].minAtMS; newMin != g.minAtMS {
		g.minAtMS = newMin
		heap.Fix(&h.scopeHeap, g.heapIdx)
	}
}

func (h *readyHub) addOrUpdateDeferredLocked(e *readyEntry) {
	if existing, ok := h.deferred[e.ptr]; ok && existing != e {
		if existing.deferredIdx >= 0 {
			heap.Remove(&h.deferredHeap, existing.deferredIdx)
		}
	}
	h.deferred[e.ptr] = e
	if e.deferredIdx >= 0 {
		heap.Fix(&h.deferredHeap, e.deferredIdx)
	} else {
		heap.Push(&h.deferredHeap, e)
	}
}

func (h *readyHub) removeDeferredLocked(e *readyEntry) {
	if e == nil {
		return
	}
	if cur, ok := h.deferred[e.ptr]; ok && cur == e {
		delete(h.deferred, e.ptr)
	}
	if e.deferredIdx >= 0 {
		heap.Remove(&h.deferredHeap, e.deferredIdx)
	}
}

func (h *readyHub) removeDeferredByPtrLocked(ptr stqueue.PointerKey) {
	if existing, ok := h.deferred[ptr]; ok {
		h.removeDeferredLocked(existing)
	}
}

// VerifyInvariants checks internal consistency of readyHub's two-level scope
// heap and deferred-entry min-heap. Intended for white-box tests and diagnostics.
func (h *readyHub) VerifyInvariants() error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.deferred) != len(h.deferredHeap) {
		return fmt.Errorf("readyHub: deferred map len (%d) != deferredHeap len (%d)", len(h.deferred), len(h.deferredHeap))
	}
	for i, e := range h.deferredHeap {
		if e.deferredIdx != i {
			return fmt.Errorf("readyHub: deferredHeap[%d].deferredIdx = %d", i, e.deferredIdx)
		}
		if cur, ok := h.deferred[e.ptr]; !ok || cur != e {
			return fmt.Errorf("readyHub: deferredHeap[%d] not in deferred map", i)
		}
		if e.heapIdx >= 0 {
			return fmt.Errorf("readyHub: deferred entry also has heapIdx=%d", e.heapIdx)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.deferredHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: deferredHeap order violated at %d < parent %d", i, parent)
			}
		}
	}

	if len(h.groups) != len(h.scopeHeap) {
		return fmt.Errorf("readyHub: groups len (%d) != scopeHeap len (%d)", len(h.groups), len(h.scopeHeap))
	}
	totalSelectable := 0
	for i, g := range h.scopeHeap {
		if g.heapIdx != i {
			return fmt.Errorf("readyHub: scopeHeap[%d].heapIdx = %d", i, g.heapIdx)
		}
		if cur, ok := h.groups[g.l4]; !ok || cur != g {
			return fmt.Errorf("readyHub: scopeHeap[%d] not in groups map", i)
		}
		if len(g.ptrs) == 0 {
			return fmt.Errorf("readyHub: empty l4ReadyGroup %x still in scopeHeap", g.l4)
		}
		if g.minAtMS != g.ptrs[0].minAtMS {
			return fmt.Errorf("readyHub: group minAtMS (%d) != ptrs[0].minAtMS (%d)", g.minAtMS, g.ptrs[0].minAtMS)
		}
		if i > 0 {
			parent := (i - 1) / 2
			if h.scopeHeap.Less(i, parent) {
				return fmt.Errorf("readyHub: scopeHeap order violated at %d < parent %d", i, parent)
			}
		}
		for j, e := range g.ptrs {
			if e.heapIdx != j {
				return fmt.Errorf("readyHub: group ptrs[%d].heapIdx = %d", j, e.heapIdx)
			}
			if e.deferredIdx >= 0 {
				return fmt.Errorf("readyHub: selectable entry has deferredIdx=%d", e.deferredIdx)
			}
			if cur, ok := h.ready[e.ptr]; !ok || cur != e {
				return fmt.Errorf("readyHub: group ptrs[%d] not in ready map", j)
			}
			if j > 0 {
				parent := (j - 1) / 2
				if g.ptrs.Less(j, parent) {
					return fmt.Errorf("readyHub: group ptrs order violated at %d < parent %d", j, parent)
				}
			}
		}
		totalSelectable += len(g.ptrs)
	}
	if totalSelectable != h.selectableCount {
		return fmt.Errorf("readyHub: selectableCount (%d) != sum(group.ptrs) (%d)", h.selectableCount, totalSelectable)
	}
	if totalSelectable+len(h.deferred) != len(h.ready) {
		return fmt.Errorf("readyHub: selectable (%d) + deferred (%d) != ready (%d)", totalSelectable, len(h.deferred), len(h.ready))
	}
	return nil
}

// SetPriorityResolver binds readyHub to Table's replicated scopeControl
// priority resolver so readyHub never duplicates unpersisted priority state.
func (h *readyHub) SetPriorityResolver(fn func(stqueue.PointerKey) uint16) {
	h.mu.Lock()
	h.resolvePriority = fn
	h.mu.Unlock()
}

// SyncReady replaces the ready set with the authoritative snapshot returned by
// Table.ReadyPointers() (used on startup / crash recovery), honoring
// Table-owned AwaitingConfirm provisional leases.
func (h *readyHub) SyncReady(events []stqueue.ReadyEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	clear(h.ready)
	clear(h.deferred)
	clear(h.groups)
	clear(h.scopeHeap)
	h.scopeHeap = h.scopeHeap[:0]
	clear(h.deferredHeap)
	h.deferredHeap = h.deferredHeap[:0]
	h.selectableCount = 0

	for _, ev := range events {
		if ev.Kind != stqueue.ReadyEventReady {
			continue
		}
		prio := ev.Priority
		if prio == 0 {
			prio = stqueue.DefaultScopePriority
		}
		h.nextVer++
		e := &readyEntry{
			ptr:               ev.Pointer,
			routeHash:         ev.Pointer.RouteHash(),
			minAtMS:           ev.MinAtMS,
			count:             ev.Count,
			priority:          prio,
			awaitingConfirm:   ev.AwaitingConfirm,
			confirmDeadlineMS: ev.ProvisionalLeaseUntilMS,
			ver:               h.nextVer,
			heapIdx:           -1,
			deferredIdx:       -1,
		}
		h.ready[ev.Pointer] = e
		if ev.AwaitingConfirm {
			h.addOrUpdateDeferredLocked(e)
			continue
		}
		h.pushSelectableLocked(e)
		h.wakeOneLocked()
	}
}

// OnReadyEvent implements stqueue.ReadyEventObserver, applying Table-owned
// readiness transitions and authoritative AwaitingConfirm / ProvisionalLeaseUntilMS state.
func (h *readyHub) OnReadyEvent(ev stqueue.ReadyEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}

	switch ev.Kind {
	case stqueue.ReadyEventReady:
		prio := ev.Priority
		if prio == 0 {
			prio = stqueue.DefaultScopePriority
		}
		h.nextVer++
		e, ok := h.ready[ev.Pointer]
		if !ok {
			e = &readyEntry{
				ptr:         ev.Pointer,
				routeHash:   ev.Pointer.RouteHash(),
				minAtMS:     ev.MinAtMS,
				count:       ev.Count,
				priority:    prio,
				ver:         h.nextVer,
				heapIdx:     -1,
				deferredIdx: -1,
			}
			h.ready[ev.Pointer] = e
		} else {
			e.minAtMS = ev.MinAtMS
			e.count = ev.Count
			e.priority = prio
			e.ver = h.nextVer
		}

		if ev.AwaitingConfirm {
			e.awaitingConfirm = true
			e.confirmDeadlineMS = ev.ProvisionalLeaseUntilMS
			h.removeSelectableLocked(e)
			h.addOrUpdateDeferredLocked(e)
			return
		}

		h.removeDeferredByPtrLocked(ev.Pointer)
		e.awaitingConfirm = false
		e.confirmDeadlineMS = 0
		if e.heapIdx >= 0 {
			h.fixSelectableLocked(e)
		} else {
			h.pushSelectableLocked(e)
		}
		h.wakeOneLocked()

	case stqueue.ReadyEventEmpty, stqueue.ReadyEventParked:
		if e, ok := h.ready[ev.Pointer]; ok {
			h.removeSelectableLocked(e)
			delete(h.ready, ev.Pointer)
		}
		h.removeDeferredByPtrLocked(ev.Pointer)
	}
}

func (h *readyHub) OnPointerReady(ptr stqueue.PointerKey, minAtMS int64, count int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}

	h.nextVer++
	e, ok := h.ready[ptr]
	if !ok {
		e = &readyEntry{
			ptr:         ptr,
			routeHash:   ptr.RouteHash(),
			minAtMS:     minAtMS,
			count:       count,
			ver:         h.nextVer,
			heapIdx:     -1,
			deferredIdx: -1,
		}
		if deferred, isDeferred := h.deferred[ptr]; isDeferred {
			e.awaitingConfirm = deferred.awaitingConfirm
			e.confirmDeadlineMS = deferred.confirmDeadlineMS
			h.addOrUpdateDeferredLocked(e)
			h.ready[ptr] = e
			return
		}
		h.ready[ptr] = e
		h.pushSelectableLocked(e)
		h.wakeOneLocked()
		return
	}

	e.minAtMS = minAtMS
	e.count = count
	e.ver = h.nextVer
	if _, isDeferred := h.deferred[ptr]; !isDeferred {
		if e.heapIdx >= 0 {
			h.fixSelectableLocked(e)
		} else {
			h.pushSelectableLocked(e)
		}
		h.wakeOneLocked()
	}
}

func (h *readyHub) OnPointerEmpty(ptr stqueue.PointerKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		h.removeSelectableLocked(e)
		delete(h.ready, ptr)
	}
	h.removeDeferredByPtrLocked(ptr)
}

func (h *readyHub) OnPointerParked(ptr stqueue.PointerKey, _ int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		h.removeSelectableLocked(e)
		delete(h.ready, ptr)
	}
	h.removeDeferredByPtrLocked(ptr)
}

// EvictIfVersion removes ptr from the ready set only if its current version
// still equals snapVer. If a concurrent ReadyEventReady bumped the pointer's
// version after SelectNext, this is a clean no-op.
func (h *readyHub) EvictIfVersion(ptr stqueue.PointerKey, snapVer uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	h.removeSelectableLocked(e)
	delete(h.ready, ptr)
	h.removeDeferredByPtrLocked(ptr)
	return true
}

// ParkIfVersion removes ptr from the ready set only if its current version
// still equals snapVer.
func (h *readyHub) ParkIfVersion(ptr stqueue.PointerKey, _ int64, snapVer uint64) bool {
	return h.EvictIfVersion(ptr, snapVer)
}

// UpdateMinAtIfVersion updates ptr's minAtMS/count only if its current version
// still equals snapVer.
func (h *readyHub) UpdateMinAtIfVersion(ptr stqueue.PointerKey, minAtMS int64, count int64, snapVer uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	e.minAtMS = minAtMS
	e.count = count
	if _, isDeferred := h.deferred[ptr]; !isDeferred {
		if e.heapIdx >= 0 {
			h.fixSelectableLocked(e)
		} else {
			h.pushSelectableLocked(e)
		}
		h.wakeOneLocked()
	}
	return true
}

// DeferTransientIfVersion places a brief transient deferral on ptr only if its
// current version still equals snapVer.
func (h *readyHub) DeferTransientIfVersion(ptr stqueue.PointerKey, deadlineMS int64, snapVer uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok || e.ver != snapVer {
		return false
	}
	if existing, isDeferred := h.deferred[ptr]; isDeferred && existing.awaitingConfirm {
		if deadlineMS > existing.confirmDeadlineMS {
			existing.confirmDeadlineMS = deadlineMS
			h.addOrUpdateDeferredLocked(existing)
		}
		return true
	}
	e.confirmDeadlineMS = deadlineMS
	h.removeSelectableLocked(e)
	h.addOrUpdateDeferredLocked(e)
	return true
}

// DeferTransient briefly keeps ptr out of the ready selection heap without
// marking it as awaitingConfirm so ClaimWork never spins on a temporarily
// unclaimable pointer (e.g. sequential-busy or concurrent pendingClaims).
func (h *readyHub) DeferTransient(ptr stqueue.PointerKey, deadlineMS int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok {
		return
	}
	if existing, isDeferred := h.deferred[ptr]; isDeferred && existing.awaitingConfirm {
		if deadlineMS > existing.confirmDeadlineMS {
			existing.confirmDeadlineMS = deadlineMS
			h.addOrUpdateDeferredLocked(existing)
		}
		return
	}
	e.confirmDeadlineMS = deadlineMS
	h.removeSelectableLocked(e)
	h.addOrUpdateDeferredLocked(e)
}

// ReleaseExpiredDeferrals releases any awaitingConfirm deferrals whose provisional
// deadline has passed and wakes a waiting worker for each released pointer.
func (h *readyHub) ReleaseExpiredDeferrals(nowMS int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	before := h.selectableCount
	h.releaseExpiredDeferralsLocked(nowMS)
	for i := before; i < h.selectableCount; i++ {
		h.wakeOneLocked()
	}
}

func (h *readyHub) releaseExpiredDeferralsLocked(nowMS int64) int64 {
	for len(h.deferredHeap) > 0 && h.deferredHeap[0].confirmDeadlineMS <= nowMS {
		e := heap.Pop(&h.deferredHeap).(*readyEntry)
		delete(h.deferred, e.ptr)
		e.awaitingConfirm = false
		e.confirmDeadlineMS = 0
		if cur, stillReady := h.ready[e.ptr]; stillReady && cur == e && e.heapIdx < 0 {
			h.nextVer++
			e.ver = h.nextVer
			h.pushSelectableLocked(e)
		}
	}
	if len(h.deferredHeap) > 0 {
		return h.deferredHeap[0].confirmDeadlineMS
	}
	return 0
}

// IsAwaitingConfirm reports whether ptr is currently deferred in awaitingConfirm.
func (h *readyHub) IsAwaitingConfirm(ptr stqueue.PointerKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.deferred[ptr]
	return ok && e.awaitingConfirm
}

func (h *readyHub) entryPriorityLocked(e *readyEntry) uint16 {
	if h.resolvePriority != nil {
		if p := h.resolvePriority(e.ptr); p > 0 {
			return p
		}
	}
	if e.priority > 0 {
		return e.priority
	}
	return stqueue.DefaultScopePriority
}

func (h *readyHub) effectivePriorityLocked(ptr stqueue.PointerKey) uint16 {
	if h.resolvePriority != nil {
		if p := h.resolvePriority(ptr); p > 0 {
			return p
		}
	}
	if e, ok := h.ready[ptr]; ok && e.priority > 0 {
		return e.priority
	}
	return stqueue.DefaultScopePriority
}

// EffectivePriority returns the resolved scheduling weight for ptr
// (Pointer -> L4 -> L3 -> L2 -> L1 -> DefaultScopePriority).
func (h *readyHub) EffectivePriority(ptr stqueue.PointerKey) uint16 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.effectivePriorityLocked(ptr)
}

// SelectNext picks the next due ready pointer using the 25% earliest-due /
// 75% scope-capped top-N weighted-priority shuffle policy and returns its
// current readiness version for version-gated ClaimWork synchronization.
func (h *readyHub) SelectNext(nowMS, lookaheadMS int64) (stqueue.PointerKey, uint16, int64, uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	earliestDeferralMS := h.releaseExpiredDeferralsLocked(nowMS)
	cutoffMS := nowMS + lookaheadMS

	if len(h.scopeHeap) == 0 || h.scopeHeap[0].minAtMS > cutoffMS {
		var nextWakeMS int64
		if len(h.scopeHeap) > 0 {
			nextWakeMS = h.scopeHeap[0].minAtMS - lookaheadMS
		}
		if earliestDeferralMS > 0 && (nextWakeMS == 0 || earliestDeferralMS < nextWakeMS) {
			nextWakeMS = earliestDeferralMS
		}
		return stqueue.PointerKey{}, 0, nextWakeMS, 0, false
	}

	seq := h.selectSeq
	h.selectSeq++

	// 25% of selections: global earliest-due SLA (prevents starvation of
	// low-priority functions and guarantees oldest-work tail latency).
	if seq%4 == 0 {
		e := h.scopeHeap[0].ptrs[0]
		return e.ptr, h.entryPriorityLocked(e), 0, e.ver, true
	}

	// 75% of selections: 2-level scope-capped top-N weighted-priority shuffle.
	var winG *l4ReadyGroup
	if len(h.scopeHeap) == 1 {
		winG = h.scopeHeap[0]
	} else {
		poppedGroups := h.selectPoppedGroups[:0]
		candidates := h.selectCandidates[:0]
		var totalWeight uint64

		for len(h.scopeHeap) > 0 && len(candidates) < h.topN {
			if h.scopeHeap[0].minAtMS > cutoffMS {
				break
			}
			g := heap.Pop(&h.scopeHeap).(*l4ReadyGroup)
			poppedGroups = append(poppedGroups, g)

			w := h.entryPriorityLocked(g.ptrs[0])
			if w == 0 {
				w = 1
			}
			gw := uint64(w) * uint64(min(len(g.ptrs), h.scopeCap))
			candidates = append(candidates, scopeCandidate{group: g, weight: gw})
			totalWeight += gw
		}
		for _, g := range poppedGroups {
			heap.Push(&h.scopeHeap, g)
		}

		if len(candidates) == 0 {
			winG = h.scopeHeap[0]
		} else if len(candidates) == 1 {
			winG = candidates[0].group
		} else {
			target := h.rng.Uint64N(totalWeight)
			var acc uint64
			winG = candidates[len(candidates)-1].group
			for _, c := range candidates {
				acc += c.weight
				if target < acc {
					winG = c.group
					break
				}
			}
		}

		clear(poppedGroups)
		h.selectPoppedGroups = poppedGroups[:0]
		clear(candidates)
		h.selectCandidates = candidates[:0]
	}

	if len(winG.ptrs) == 1 || h.scopeCap <= 1 {
		e := winG.ptrs[0]
		w := h.entryPriorityLocked(e)
		if w == 0 {
			w = 1
		}
		return e.ptr, w, 0, e.ver, true
	}

	// Pop up to scopeCap due entries from winG.ptrs and select weighted by
	// each entry's effective priority (honoring per-pointer overrides).
	poppedPtrs := h.selectPoppedPtrs[:0]
	var ptrTotalWeight uint64
	for len(winG.ptrs) > 0 && len(poppedPtrs) < h.scopeCap {
		if winG.ptrs[0].minAtMS > cutoffMS {
			break
		}
		e := heap.Pop(&winG.ptrs).(*readyEntry)
		w := h.entryPriorityLocked(e)
		if w == 0 {
			w = 1
		}
		poppedPtrs = append(poppedPtrs, ptrCandidate{entry: e, weight: w})
		ptrTotalWeight += uint64(w)
	}
	for _, c := range poppedPtrs {
		heap.Push(&winG.ptrs, c.entry)
	}

	var chosen ptrCandidate
	if len(poppedPtrs) == 1 {
		chosen = poppedPtrs[0]
	} else {
		target := h.rng.Uint64N(ptrTotalWeight)
		var acc uint64
		chosen = poppedPtrs[len(poppedPtrs)-1]
		for _, c := range poppedPtrs {
			acc += uint64(c.weight)
			if target < acc {
				chosen = c
				break
			}
		}
	}

	clear(poppedPtrs)
	h.selectPoppedPtrs = poppedPtrs[:0]

	return chosen.entry.ptr, chosen.weight, 0, chosen.entry.ver, true
}

// HasDueWork reports whether readyHub currently has at least one selectable
// pointer due within lookaheadMS at nowMS.
func (h *readyHub) HasDueWork(nowMS, lookaheadMS int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.scopeHeap) > 0 && h.scopeHeap[0].minAtMS <= nowMS+lookaheadMS
}

// WakeOne wakes the oldest sleeping WaitForReady caller, if any.
func (h *readyHub) WakeOne() {
	h.mu.Lock()
	h.wakeOneLocked()
	h.mu.Unlock()
}

func (h *readyHub) wakeOneLocked() {
	for len(h.waiters) > 0 {
		w := h.waiters[0]
		h.waiters[0] = nil
		h.waiters = h.waiters[1:]
		if !w.done {
			w.done = true
			close(w.ch)
			return
		}
	}
}

// WaitForReady parks the caller in FIFO order until a pointer becomes ready
// within lookaheadMS, wakeAtMS / timeout elapses, ctx is canceled, or the hub
// closes.
func (h *readyHub) WaitForReady(ctx context.Context, lookaheadMS, wakeAtMS int64, timeout time.Duration, clk sys.Clock) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return stqueue.ErrClosed
	}
	nowMS := clk.NowMS()
	if len(h.scopeHeap) > 0 && h.scopeHeap[0].minAtMS <= nowMS+lookaheadMS {
		h.mu.Unlock()
		return nil
	}
	w := &readyWaiter{ch: make(chan struct{})}
	h.waiters = append(h.waiters, w)
	h.mu.Unlock()

	cleanup := func() {
		h.mu.Lock()
		w.done = true
		// Compact dead waiters at the front to keep slice bounded.
		for len(h.waiters) > 0 && h.waiters[0].done {
			h.waiters[0] = nil
			h.waiters = h.waiters[1:]
		}
		h.mu.Unlock()
	}

	waitDur := timeout
	if wakeAtMS > 0 {
		untilWake := time.Duration(wakeAtMS-nowMS) * time.Millisecond
		if untilWake < time.Millisecond {
			untilWake = time.Millisecond
		}
		if waitDur <= 0 || untilWake < waitDur {
			waitDur = untilWake
		}
	}

	var timerCh <-chan struct{}
	var clkTimer sys.Timer
	var wallTimer *time.Timer
	if waitDur > 0 {
		ch := make(chan struct{})
		timerCh = ch
		var fireOnce sync.Once
		fire := func() { fireOnce.Do(func() { close(ch) }) }
		// Arm both the logical clock timer (so SimClock/FakeClock.Advance wakes
		// immediately) and a wall-clock guard (so a frozen SimClock never
		// deadlocks a bounded ClaimWork Timeout).
		clkTimer = clk.AfterFunc(waitDur, fire)
		if timeout > 0 {
			wallTimer = time.AfterFunc(timeout, fire)
		}
	}

	defer func() {
		if clkTimer != nil {
			clkTimer.Stop()
		}
		if wallTimer != nil {
			wallTimer.Stop()
		}
		cleanup()
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.ch:
		return nil
	case <-timerCh:
		return errWaitTimeout
	}
}

func (h *readyHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for _, w := range h.waiters {
		if !w.done {
			w.done = true
			close(w.ch)
		}
	}
	h.waiters = nil
}
