package cluster

import (
	"context"
	"sync"
	"sync/atomic"

	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const queueRotateProbeConcurrency = 4

type queueRotateProbeReq struct {
	shardID     uint32
	nowMS       int64
	lookaheadMS int64
}

// shouldEnableAsyncQueueRotateProbe mirrors queueengine's AsyncColdSpillAuto
// convention: enable the node-level async rotating-probe worker pool on real
// clocks, and leave ClaimWorkDeps.TriggerRotateProbe nil under deterministic
// *sim.SimClock so simulation tests use the deterministic single-flighted
// inline fallback unless explicitly overridden for testing.
func shouldEnableAsyncQueueRotateProbe(clk sys.Clock) bool {
	_, isSim := clk.(*sim.SimClock)
	return !isSim
}

// queueRotateProbePool executes rotating ProbeOverflowIntoHub passes
// asynchronously off the ClaimWork / TryClaimWorkOnce hot path using a bounded
// node-level worker pool (zero per-shard idle goroutines).
//
// Invariants:
//   - At most maxWorkers goroutines run concurrently node-wide (spawned lazily
//     via startBG so nodes without queue ClaimWork traffic spawn zero workers).
//   - At most 1 rotating probe executes per shard at a time (inFlight[shardID]).
//   - Repeated triggers for the same shard coalesce into a single pending entry
//     keeping max(nowMS) and max(lookaheadMS), including triggers arriving while
//     a probe for that shard is already in flight.
//   - Lock ordering: mu is a strict leaf mutex and is NEVER held while calling
//     startBG (which acquires Node.mu) or runProbe.
type queueRotateProbePool struct {
	maxWorkers int
	ctx        context.Context
	startBG    func(fn func()) bool
	runProbe   func(ctx context.Context, req queueRotateProbeReq)

	mu        sync.Mutex
	closed    bool
	stopCh    chan struct{}
	wakeCh    chan struct{}
	pending   map[uint32]queueRotateProbeReq
	order     []uint32
	orderHead int
	inQueue   map[uint32]struct{}
	inFlight  map[uint32]struct{}
	workers   int
	executed  atomic.Uint64
}

func newQueueRotateProbePool(
	ctx context.Context,
	maxWorkers int,
	startBG func(fn func()) bool,
	runProbe func(ctx context.Context, req queueRotateProbeReq),
) *queueRotateProbePool {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxWorkers <= 0 {
		maxWorkers = queueRotateProbeConcurrency
	}
	return &queueRotateProbePool{
		maxWorkers: maxWorkers,
		ctx:        ctx,
		startBG:    startBG,
		runProbe:   runProbe,
		stopCh:     make(chan struct{}),
		wakeCh:     make(chan struct{}, maxWorkers),
		pending:    make(map[uint32]queueRotateProbeReq),
		inQueue:    make(map[uint32]struct{}),
		inFlight:   make(map[uint32]struct{}),
	}
}

func (p *queueRotateProbePool) signalWake() {
	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
}

// Trigger schedules (or coalesces into) an asynchronous rotating overflow probe
// for shardID without blocking the caller.
func (p *queueRotateProbePool) Trigger(shardID uint32, nowMS, lookaheadMS int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed || p.ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	if cur, ok := p.pending[shardID]; ok {
		if nowMS > cur.nowMS {
			cur.nowMS = nowMS
		}
		if lookaheadMS > cur.lookaheadMS {
			cur.lookaheadMS = lookaheadMS
		}
		p.pending[shardID] = cur
	} else {
		p.pending[shardID] = queueRotateProbeReq{
			shardID:     shardID,
			nowMS:       nowMS,
			lookaheadMS: lookaheadMS,
		}
	}
	if _, busy := p.inFlight[shardID]; !busy {
		if _, queued := p.inQueue[shardID]; !queued {
			p.order = append(p.order, shardID)
			p.inQueue[shardID] = struct{}{}
		}
	}
	queuedCount := len(p.order) - p.orderHead
	shouldSpawn := false
	if p.workers < p.maxWorkers && queuedCount > 0 && p.workers < len(p.inFlight)+queuedCount {
		p.workers++
		shouldSpawn = true
	}
	p.mu.Unlock()

	if shouldSpawn {
		if !p.startBG(p.workerLoop) {
			p.mu.Lock()
			p.workers--
			p.mu.Unlock()
			return
		}
	}
	p.signalWake()
}

func (p *queueRotateProbePool) popNext() (req queueRotateProbeReq, ok bool, stop bool, more bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil {
		return queueRotateProbeReq{}, false, true, false
	}
	for p.orderHead < len(p.order) {
		sid := p.order[p.orderHead]
		p.order[p.orderHead] = 0
		p.orderHead++
		delete(p.inQueue, sid)
		if p.orderHead == len(p.order) {
			p.order = p.order[:0]
			p.orderHead = 0
		} else if p.orderHead >= 64 && p.orderHead*2 >= len(p.order) {
			n := copy(p.order, p.order[p.orderHead:])
			clear(p.order[n:])
			p.order = p.order[:n]
			p.orderHead = 0
		}
		if _, busy := p.inFlight[sid]; busy {
			continue
		}
		r, exists := p.pending[sid]
		if !exists {
			continue
		}
		delete(p.pending, sid)
		p.inFlight[sid] = struct{}{}
		return r, true, false, p.orderHead < len(p.order)
	}
	return queueRotateProbeReq{}, false, false, false
}

func (p *queueRotateProbePool) finishShard(shardID uint32) {
	p.mu.Lock()
	delete(p.inFlight, shardID)
	requeued := false
	if !p.closed && p.ctx.Err() == nil {
		if _, stillPending := p.pending[shardID]; stillPending {
			if _, queued := p.inQueue[shardID]; !queued {
				p.order = append(p.order, shardID)
				p.inQueue[shardID] = struct{}{}
				requeued = true
			}
		}
	}
	p.mu.Unlock()
	if requeued {
		p.signalWake()
	}
}

func (p *queueRotateProbePool) runOne(req queueRotateProbeReq) {
	defer p.finishShard(req.shardID)
	p.executed.Add(1)
	p.runProbe(p.ctx, req)
}

// ExecutedCount returns the total number of rotating probe invocations started
// by workers in this pool.
func (p *queueRotateProbePool) ExecutedCount() uint64 {
	if p == nil {
		return 0
	}
	return p.executed.Load()
}

// DropShard removes any pending (not yet started) rotating probe request for
// shardID so a stale request from an unmounted shard cannot execute against a
// later remount of the same shardID.
func (p *queueRotateProbePool) DropShard(shardID uint32) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.pending, shardID)
	delete(p.inQueue, shardID)
	p.mu.Unlock()
}

func (p *queueRotateProbePool) workerLoop() {
	defer func() {
		p.mu.Lock()
		p.workers--
		p.mu.Unlock()
	}()
	for {
		req, ok, stop, more := p.popNext()
		if stop {
			return
		}
		if ok {
			if more {
				p.signalWake()
			}
			p.runOne(req)
			continue
		}
		select {
		case <-p.stopCh:
			return
		case <-p.ctx.Done():
			return
		case <-p.wakeCh:
		}
	}
}

// Close stops accepting new triggers, drops queued entries, and wakes all
// idle workers so they exit promptly. Safe to call multiple times.
func (p *queueRotateProbePool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	clear(p.pending)
	clear(p.inQueue)
	clear(p.order)
	p.order = nil
	p.orderHead = 0
	close(p.stopCh)
	p.mu.Unlock()
}

func (n *Node) triggerRotateProbeFn(shardID uint32) func(nowMS, lookaheadMS int64) {
	if n == nil {
		return nil
	}
	pool := n.queueRotateProbe.Load()
	if pool == nil {
		return nil
	}
	return func(nowMS, lookaheadMS int64) {
		pool.Trigger(shardID, nowMS, lookaheadMS)
	}
}

func (n *Node) runQueueRotateProbe(ctx context.Context, req queueRotateProbeReq) {
	if ctx.Err() != nil {
		return
	}
	ms := n.mountedShardFast(req.shardID)
	if ms == nil || ms.replica == nil {
		return
	}
	if ms.queueGroup != nil {
		if ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() || ms.queueGroup.IsFenced() {
			return
		}
		if ms.replica.CheckPrimaryWrite() != nil {
			return
		}
		if ms.queueGroup.Role() != queuev2.RolePrimary || ms.queueGroup.NeedsCatchup() {
			return
		}
		hub := ms.queueGroup.ReadyHub()
		if hub == nil || hub.IsClosed() || hub.IsResyncing() || !hub.NeedsRotateProbe() || !hub.IsOverflowed() {
			return
		}
		nowMS := req.nowMS
		if cur := n.clock.NowMS(); cur > nowMS {
			nowMS = cur
		}
		ms.queueGroup.ProbeOverflowIntoHub(ctx, nowMS, req.lookaheadMS, true)
		return
	}
	if ms.queue == nil {
		return
	}
	if ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() || ms.queue.IsFenced() {
		return
	}
	if ms.replica.CheckPrimaryWrite() != nil {
		return
	}
	hub := ms.queue.ReadyHub()
	if hub == nil || hub.IsClosed() || hub.IsResyncing() || !hub.NeedsRotateProbe() {
		return
	}
	nowMS := req.nowMS
	if cur := ms.queue.EffectiveNowMS(n.clock.NowMS()); cur > nowMS {
		nowMS = cur
	}
	_ = ms.queue.WithTable(func(tbl *queueengine.Table) error {
		if ctx.Err() != nil || ms.queue.IsFenced() || hub.IsClosed() || hub.IsResyncing() || !hub.NeedsRotateProbe() {
			return nil
		}
		if ms.replica.CheckPrimaryWrite() != nil {
			return nil
		}
		if !hub.IsOverflowed() && !tbl.HasEvictedReadyPointers() {
			return nil
		}
		_, sErr := tbl.ProbeOverflowIntoHub(hub, nowMS, req.lookaheadMS, true)
		if queueengine.IsTerminalPromoteError(sErr) {
			return sErr
		}
		return nil
	})
}
