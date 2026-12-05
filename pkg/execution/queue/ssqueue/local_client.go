package ssqueue

import (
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
// It owns an in-process readyHub (implementing stqueue.ReadyObserver) with
// 1-boolean provisional awaitingConfirm holds, out-of-band hierarchical scope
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
	wal      *wal.WAL
	walCoord *wal.NodeWALCoordinator
	localLog *stqueue.LocalLog

	// Provisional lease tracking so ConfirmLease/AckLease/Requeue/CancelItem
	// can release awaitingConfirm on the owning pointer in O(1).
	provMu     sync.Mutex
	provByItem map[uint64]stqueue.PointerKey
	provByPtr  map[stqueue.PointerKey]int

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
		clk:        o.clock,
		opts:       o,
		hub:        hub,
		provByItem: make(map[uint64]stqueue.PointerKey),
		provByPtr:  make(map[stqueue.PointerKey]int),
		stopCh:     make(chan struct{}),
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
		w, err := wal.Open(walFS, wal.WithClock(o.clock), wal.WithPerShardLSN(true))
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

		shOpts := stqueue.ShardOptions{
			ShardID:                 o.shardID,
			VShard:                  o.vshard,
			WAL:                     w,
			WALCoord:                coord,
			Cold:                    cold,
			Clock:                   o.clock,
			Observer:                hub,
			AutoPersist:             true,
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
			_ = cold.Close()
			_ = w.Close()
			return nil, fmt.Errorf("ssqueue: open statestore shard: %w", err)
		}
		lb.wal = w
		lb.walCoord = coord
		lb.cold = cold
		lb.shard = sh
		lb.table = sh.Table()
	}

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
			b.hub.ReleaseExpiredHolds(nowMS)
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

func (b *LocalBackend) Enqueue(ctx context.Context, req EnqueueReq) (stqueue.EnqueueResp, error) {
	if req.PriorityHint > 0 {
		// Pre-stage deduplication: only updates scopePriority when changed and
		// not overridden by a newer explicit SetScopePriority call.
		b.hub.ApplyEnqueueHint(req.Pointer.Scope.L4, req.PriorityHint, req.PriorityVersion)
	}
	return b.table.Enqueue(ctx, req.EnqueueReq)
}

func (b *LocalBackend) SetScopePriority(_ context.Context, req SetScopePriorityReq) error {
	b.hub.SetScopePriority(req)
	return nil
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
		deadlineMS = b.clk.NowMS() + req.Timeout.Milliseconds()
		wallDeadline = time.Now().Add(req.Timeout)
	}

	for {
		if err := ctx.Err(); err != nil {
			return ClaimWorkResp{}, err
		}
		if b.closed.Load() {
			return ClaimWorkResp{}, stqueue.ErrClosed
		}

		nowMS := b.clk.NowMS()
		ptr, prio, nextWakeMS, ok := b.hub.SelectNext(nowMS, req.LookaheadMS)
		if !ok {
			// Check if due L0 or parked items can be promoted right now before parking.
			st := b.table.Stats()
			promoted := 0
			if st.L0ItemCount > 0 {
				n, _ := b.table.PromoteDue(ctx, nowMS)
				promoted += n
			}
			if st.ParkedPointerCount > 0 {
				n, _ := b.table.UnparkExpired(ctx, nowMS)
				promoted += n
			}
			if promoted > 0 {
				ptr, prio, nextWakeMS, ok = b.hub.SelectNext(nowMS, req.LookaheadMS)
			}
		}

		if ok {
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
				if req.Provisional {
					b.trackProvisional(ptr, resp.Items)
				}
				return ClaimWorkResp{
					Pointer:        ptr,
					Items:          resp.Items,
					RemainingCount: resp.RemainingCount,
					NextAtMS:       resp.NextAtMS,
					Priority:       prio,
				}, nil
			}
			// Pointer yielded 0 claimable items (e.g. race with cancel or only
			// future items remain). Synchronize readyHub and retry immediately.
			if resp.Parked {
				b.hub.OnPointerParked(ptr, resp.WakeAtMS)
			} else if resp.RemainingCount == 0 {
				b.hub.OnPointerEmpty(ptr)
			} else if resp.NextAtMS > nowMS+req.LookaheadMS {
				b.hub.OnPointerReady(ptr, resp.NextAtMS, resp.RemainingCount)
			}
			continue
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
		if err := b.hub.WaitForReady(ctx, nextWakeMS, waitDur, b.clk); err != nil {
			if errors.Is(err, errWaitTimeout) {
				if deadlineMS > 0 && (b.clk.NowMS() >= deadlineMS || (!wallDeadline.IsZero() && !time.Now().Before(wallDeadline))) {
					return ClaimWorkResp{}, nil
				}
				continue
			}
			return ClaimWorkResp{}, err
		}
	}
}

func (b *LocalBackend) trackProvisional(ptr stqueue.PointerKey, items []stqueue.ClaimedItem) {
	if len(items) == 0 {
		return
	}
	var maxExpiry int64
	b.provMu.Lock()
	for _, it := range items {
		b.provByItem[it.ItemIDHash] = ptr
		b.provByPtr[ptr]++
		if it.LeaseExpiresAtMS > maxExpiry {
			maxExpiry = it.LeaseExpiresAtMS
		}
	}
	b.provMu.Unlock()
	if maxExpiry <= 0 {
		maxExpiry = b.clk.NowMS() + b.opts.provisionalLeaseTTL.Milliseconds()
	}
	b.hub.MarkAwaitingConfirm(ptr, maxExpiry)
}

func (b *LocalBackend) untrackProvisionalItem(itemHash uint64, clearHold bool) {
	b.provMu.Lock()
	ptr, ok := b.provByItem[itemHash]
	var release bool
	if ok {
		delete(b.provByItem, itemHash)
		b.provByPtr[ptr]--
		if b.provByPtr[ptr] <= 0 {
			delete(b.provByPtr, ptr)
			release = true
		}
	}
	b.provMu.Unlock()
	if release && clearHold {
		b.hub.ClearAwaitingConfirm(ptr)
	}
}

func (b *LocalBackend) ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	resp, err := b.table.ClaimBatch(ctx, req)
	if err == nil && req.Provisional && len(resp.Items) > 0 {
		b.trackProvisional(req.Pointer, resp.Items)
	}
	return resp, err
}

func (b *LocalBackend) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) error {
	err := b.table.ConfirmLease(ctx, req)
	if err == nil {
		b.untrackProvisionalItem(req.ItemIDHash, true)
	}
	return err
}

func (b *LocalBackend) ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) error {
	err := b.table.ExtendLease(ctx, req)
	if err == nil && req.Confirm {
		b.untrackProvisionalItem(req.ItemIDHash, true)
	}
	return err
}

func (b *LocalBackend) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	err := b.table.AckLease(ctx, req)
	if err == nil {
		b.untrackProvisionalItem(req.ItemIDHash, true)
	}
	return err
}

func (b *LocalBackend) CommitLease(ctx context.Context, req stqueue.CommitLeaseReq) ([]stqueue.EnqueueResp, error) {
	resps, err := b.table.CommitLease(ctx, req)
	if err == nil {
		b.untrackProvisionalItem(req.Ack.ItemIDHash, true)
	}
	return resps, err
}

func (b *LocalBackend) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	err := b.table.UnclaimAndPark(ctx, req)
	if err == nil {
		parked := req.ParkWakeAtMS > 0 || req.ParkTTLMS > 0
		for _, it := range req.Items {
			// If parked, OnPointerParked already removed ptr from readyHub; if not
			// parked, clearing awaitingConfirm puts ptr back into the ready heap.
			b.untrackProvisionalItem(it.ItemIDHash, !parked)
		}
		if !parked {
			b.hub.ClearAwaitingConfirm(req.Pointer)
		}
	}
	return err
}

func (b *LocalBackend) Requeue(ctx context.Context, req stqueue.RequeueReq) error {
	err := b.table.Requeue(ctx, req)
	if err == nil {
		b.untrackProvisionalItem(req.ItemIDHash, true)
	}
	return err
}

func (b *LocalBackend) CancelItem(ctx context.Context, req stqueue.CancelItemReq) error {
	err := b.table.CancelItem(ctx, req)
	if err == nil {
		b.untrackProvisionalItem(req.ItemIDHash, true)
	}
	return err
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
		b.hub.ReleaseExpiredHolds(b.clk.NowMS())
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

func (b *LocalBackend) Close() error {
	b.closed.Store(true)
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
// readyHub: push-based pointer readiness, awaitingConfirm hold, hierarchical
// scopePriority, 25/75 weighted-priority selector, and FIFO waiter queue.
// -----------------------------------------------------------------------------

var errWaitTimeout = errors.New("ssqueue: readyHub wait timeout")

type readyEntry struct {
	ptr               stqueue.PointerKey
	minAtMS           int64
	count             int64
	awaitingConfirm   bool
	confirmDeadlineMS int64
	heapIdx           int
}

type readyMinHeap []*readyEntry

func (h readyMinHeap) Len() int { return len(h) }
func (h readyMinHeap) Less(i, j int) bool {
	if h[i].minAtMS != h[j].minAtMS {
		return h[i].minAtMS < h[j].minAtMS
	}
	return h[i].ptr.RouteHash() < h[j].ptr.RouteHash()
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

type priorityEntry struct {
	priority uint16
	version  uint64
	explicit bool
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

	ready   map[stqueue.PointerKey]*readyEntry
	held    map[stqueue.PointerKey]*readyEntry
	minHeap readyMinHeap
	waiters []*readyWaiter

	ptrPriority map[stqueue.PointerKey]priorityEntry
	l4Priority  map[[16]byte]priorityEntry
	l3Priority  map[[16]byte]priorityEntry
	l2Priority  map[[16]byte]priorityEntry
	l1Priority  map[[16]byte]priorityEntry

	selectSeq uint64
	rng       *rand.Rand
}

var _ stqueue.ReadyObserver = (*readyHub)(nil)

func newReadyHub(topN, scopeCap int) *readyHub {
	if topN <= 0 {
		topN = defaultReadySelectorTopN
	}
	if scopeCap <= 0 {
		scopeCap = defaultReadySelectorScopeCap
	}
	return &readyHub{
		topN:        topN,
		scopeCap:    scopeCap,
		ready:       make(map[stqueue.PointerKey]*readyEntry),
		held:        make(map[stqueue.PointerKey]*readyEntry),
		ptrPriority: make(map[stqueue.PointerKey]priorityEntry),
		l4Priority:  make(map[[16]byte]priorityEntry),
		l3Priority:  make(map[[16]byte]priorityEntry),
		l2Priority:  make(map[[16]byte]priorityEntry),
		l1Priority:  make(map[[16]byte]priorityEntry),
		rng:         rand.New(rand.NewPCG(0x5eed1234, 0x9e3779b9)),
	}
}

func (h *readyHub) OnPointerReady(ptr stqueue.PointerKey, minAtMS int64, count int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}

	e, ok := h.ready[ptr]
	if !ok {
		e = &readyEntry{
			ptr:     ptr,
			minAtMS: minAtMS,
			count:   count,
			heapIdx: -1,
		}
		if held, isHeld := h.held[ptr]; isHeld {
			e.awaitingConfirm = true
			e.confirmDeadlineMS = held.confirmDeadlineMS
			h.held[ptr] = e
			h.ready[ptr] = e
			return
		}
		h.ready[ptr] = e
		heap.Push(&h.minHeap, e)
		h.wakeOneLocked()
		return
	}

	e.minAtMS = minAtMS
	e.count = count
	if !e.awaitingConfirm {
		if e.heapIdx >= 0 {
			heap.Fix(&h.minHeap, e.heapIdx)
		} else {
			heap.Push(&h.minHeap, e)
		}
		h.wakeOneLocked()
	}
}

func (h *readyHub) OnPointerEmpty(ptr stqueue.PointerKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok {
		return
	}
	if e.heapIdx >= 0 {
		heap.Remove(&h.minHeap, e.heapIdx)
	}
	delete(h.ready, ptr)
}

func (h *readyHub) OnPointerParked(ptr stqueue.PointerKey, _ int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.ready[ptr]; ok {
		if e.heapIdx >= 0 {
			heap.Remove(&h.minHeap, e.heapIdx)
		}
		delete(h.ready, ptr)
	}
	delete(h.held, ptr)
}

// MarkAwaitingConfirm holds ptr out of the ready selection heap while the
// executor runs its provisional constraint check, until ClearAwaitingConfirm
// or deadlineMS expires.
func (h *readyHub) MarkAwaitingConfirm(ptr stqueue.PointerKey, deadlineMS int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.ready[ptr]
	if !ok {
		e = &readyEntry{
			ptr:               ptr,
			awaitingConfirm:   true,
			confirmDeadlineMS: deadlineMS,
			heapIdx:           -1,
		}
		h.held[ptr] = e
		return
	}
	e.awaitingConfirm = true
	e.confirmDeadlineMS = deadlineMS
	if e.heapIdx >= 0 {
		heap.Remove(&h.minHeap, e.heapIdx)
	}
	h.held[ptr] = e
}

// ClearAwaitingConfirm immediately returns ptr to the ready selection heap if
// it still has ready work and wakes one idle waiter.
func (h *readyHub) ClearAwaitingConfirm(ptr stqueue.PointerKey) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.held[ptr]
	if !ok {
		return
	}
	delete(h.held, ptr)
	e.awaitingConfirm = false
	e.confirmDeadlineMS = 0
	if _, stillReady := h.ready[ptr]; stillReady && e.heapIdx < 0 {
		heap.Push(&h.minHeap, e)
		h.wakeOneLocked()
	}
}

// ReleaseExpiredHolds releases any awaitingConfirm holds whose provisional
// deadline has passed and wakes a waiting worker for each released pointer.
func (h *readyHub) ReleaseExpiredHolds(nowMS int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	before := len(h.minHeap)
	h.releaseExpiredHoldsLocked(nowMS)
	for i := before; i < len(h.minHeap); i++ {
		h.wakeOneLocked()
	}
}

func (h *readyHub) releaseExpiredHoldsLocked(nowMS int64) int64 {
	var earliest int64
	for ptr, e := range h.held {
		if e.confirmDeadlineMS <= nowMS {
			delete(h.held, ptr)
			e.awaitingConfirm = false
			e.confirmDeadlineMS = 0
			if _, stillReady := h.ready[ptr]; stillReady && e.heapIdx < 0 {
				heap.Push(&h.minHeap, e)
			}
			continue
		}
		if earliest == 0 || e.confirmDeadlineMS < earliest {
			earliest = e.confirmDeadlineMS
		}
	}
	return earliest
}

// IsAwaitingConfirm reports whether ptr is currently held in awaitingConfirm.
func (h *readyHub) IsAwaitingConfirm(ptr stqueue.PointerKey) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.held[ptr]
	return ok
}

// SetScopePriority applies an explicit or hint scope priority update.
func (h *readyHub) SetScopePriority(req SetScopePriorityReq) {
	h.mu.Lock()
	defer h.mu.Unlock()

	applyMap := func(m map[[16]byte]priorityEntry, key [16]byte) {
		cur, exists := m[key]
		if req.Explicit {
			if req.Priority == 0 {
				delete(m, key)
				return
			}
			m[key] = priorityEntry{priority: req.Priority, version: req.Version, explicit: true}
			return
		}
		if req.Priority == 0 {
			return
		}
		if !exists || !cur.explicit || req.Version > cur.version {
			m[key] = priorityEntry{priority: req.Priority, version: req.Version, explicit: false}
		}
	}

	switch req.Level {
	case ScopePriorityPointer:
		if req.Pointer == nil {
			return
		}
		cur, exists := h.ptrPriority[*req.Pointer]
		if req.Explicit {
			if req.Priority == 0 {
				delete(h.ptrPriority, *req.Pointer)
				return
			}
			h.ptrPriority[*req.Pointer] = priorityEntry{priority: req.Priority, version: req.Version, explicit: true}
		} else if req.Priority > 0 && (!exists || !cur.explicit || req.Version > cur.version) {
			h.ptrPriority[*req.Pointer] = priorityEntry{priority: req.Priority, version: req.Version, explicit: false}
		}
	case ScopePriorityL4:
		applyMap(h.l4Priority, req.ScopeID)
	case ScopePriorityL3:
		applyMap(h.l3Priority, req.ScopeID)
	case ScopePriorityL2:
		applyMap(h.l2Priority, req.ScopeID)
	case ScopePriorityL1:
		applyMap(h.l1Priority, req.ScopeID)
	}
}

// ApplyEnqueueHint updates L4 priority with pre-stage deduplication: returns
// true only when the stored priority actually changed.
func (h *readyHub) ApplyEnqueueHint(l4 [16]byte, priority uint16, version uint64) bool {
	if priority == 0 {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	cur, exists := h.l4Priority[l4]
	if exists {
		if cur.priority == priority && (!cur.explicit || version <= cur.version) {
			return false
		}
		if cur.explicit && version <= cur.version {
			return false
		}
	}
	h.l4Priority[l4] = priorityEntry{priority: priority, version: version, explicit: false}
	return true
}

func (h *readyHub) effectivePriorityLocked(ptr stqueue.PointerKey) uint16 {
	if e, ok := h.ptrPriority[ptr]; ok && e.priority > 0 {
		return e.priority
	}
	if e, ok := h.l4Priority[ptr.Scope.L4]; ok && e.priority > 0 {
		return e.priority
	}
	if e, ok := h.l3Priority[ptr.Scope.L3]; ok && e.priority > 0 {
		return e.priority
	}
	if e, ok := h.l2Priority[ptr.Scope.L2]; ok && e.priority > 0 {
		return e.priority
	}
	if e, ok := h.l1Priority[ptr.Scope.L1]; ok && e.priority > 0 {
		return e.priority
	}
	return DefaultPriorityWeight
}

// EffectivePriority returns the resolved scheduling weight for ptr
// (Pointer -> L4 -> L3 -> L2 -> L1 -> DefaultPriorityWeight).
func (h *readyHub) EffectivePriority(ptr stqueue.PointerKey) uint16 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.effectivePriorityLocked(ptr)
}

// SelectNext picks the next due ready pointer using the 25% earliest-due /
// 75% scope-capped top-N weighted-priority shuffle policy.
func (h *readyHub) SelectNext(nowMS, lookaheadMS int64) (stqueue.PointerKey, uint16, int64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	earliestHoldMS := h.releaseExpiredHoldsLocked(nowMS)
	cutoffMS := nowMS + lookaheadMS

	if len(h.minHeap) == 0 || h.minHeap[0].minAtMS > cutoffMS {
		var nextWakeMS int64
		if len(h.minHeap) > 0 {
			nextWakeMS = h.minHeap[0].minAtMS
		}
		if earliestHoldMS > 0 && (nextWakeMS == 0 || earliestHoldMS < nextWakeMS) {
			nextWakeMS = earliestHoldMS
		}
		return stqueue.PointerKey{}, 0, nextWakeMS, false
	}

	seq := h.selectSeq
	h.selectSeq++

	// 25% of selections: global earliest-due SLA (prevents starvation of
	// low-priority functions and guarantees oldest-work tail latency).
	if seq%4 == 0 {
		e := h.minHeap[0]
		return e.ptr, h.effectivePriorityLocked(e.ptr), 0, true
	}

	// 75% of selections: scope-capped top-N weighted-priority shuffle.
	type candidate struct {
		entry  *readyEntry
		weight uint16
	}
	maxPop := max(h.topN*16, 1024)
	popped := make([]*readyEntry, 0, min(len(h.minHeap), h.topN*2))
	candidates := make([]candidate, 0, min(len(h.minHeap), h.topN))
	l4Counts := make(map[[16]byte]int, 16)
	var totalWeight uint64

	for len(h.minHeap) > 0 && len(candidates) < h.topN && len(popped) < maxPop {
		if h.minHeap[0].minAtMS > cutoffMS {
			break
		}
		e := heap.Pop(&h.minHeap).(*readyEntry)
		popped = append(popped, e)
		if l4Counts[e.ptr.Scope.L4] >= h.scopeCap {
			continue
		}
		l4Counts[e.ptr.Scope.L4]++
		w := h.effectivePriorityLocked(e.ptr)
		if w == 0 {
			w = 1
		}
		candidates = append(candidates, candidate{entry: e, weight: w})
		totalWeight += uint64(w)
	}
	for _, e := range popped {
		heap.Push(&h.minHeap, e)
	}

	if len(candidates) == 0 {
		e := h.minHeap[0]
		return e.ptr, h.effectivePriorityLocked(e.ptr), 0, true
	}
	if len(candidates) == 1 {
		return candidates[0].entry.ptr, candidates[0].weight, 0, true
	}

	target := h.rng.Uint64N(totalWeight)
	var acc uint64
	for _, c := range candidates {
		acc += uint64(c.weight)
		if target < acc {
			return c.entry.ptr, c.weight, 0, true
		}
	}
	last := candidates[len(candidates)-1]
	return last.entry.ptr, last.weight, 0, true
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

// WaitForReady parks the caller in FIFO order until a pointer becomes ready,
// wakeAtMS / timeout elapses, ctx is canceled, or the hub closes.
func (h *readyHub) WaitForReady(ctx context.Context, wakeAtMS int64, timeout time.Duration, clk sys.Clock) error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return stqueue.ErrClosed
	}
	nowMS := clk.NowMS()
	if len(h.minHeap) > 0 && h.minHeap[0].minAtMS <= nowMS {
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
