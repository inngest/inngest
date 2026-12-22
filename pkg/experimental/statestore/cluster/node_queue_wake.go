package cluster

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

type nodeQueueWaiter struct {
	ch         chan uint32         // cap 1; delivers hint shardID (0 = topology/broadcast)
	filter     map[uint32]struct{} // nil = watches all local primary queue shards
	done       bool
	linked     bool
	wokenShard uint32
	wokenAll   bool
	prev, next *nodeQueueWaiter
}

func (w *nodeQueueWaiter) matches(shardID uint32) bool {
	if len(w.filter) == 0 || shardID == 0 {
		return true
	}
	_, ok := w.filter[shardID]
	return ok
}

type nodeQueueWakeSnapshot struct {
	globalSeq uint64
	topoSeq   uint64
	shardSeqs map[uint32]uint64 // nil when unfiltered
}

// nodeQueueWakeHub multiplexes readiness and topology wakes from all local
// Queue shards on a Node onto parked ClaimWorkNode RPCs using O(1) goroutines
// per RPC (zero helper goroutines).
//
// Locking rule: nodeQueueWakeHub.mu and nonceMu are strict leaf mutexes and
// must NEVER be held while calling into Node, Replica, QueueShard, Table, or
// ReadyHub, or while blocking on channels.
type nodeQueueWakeHub struct {
	clock sys.Clock

	mu              sync.Mutex
	closed          bool
	closedCh        chan struct{}
	globalSeq       uint64
	topoSeq         uint64
	shardSeq        map[uint32]uint64
	lastHintSID     uint32
	waitHead        *nodeQueueWaiter
	waitTail        *nodeQueueWaiter
	waitCount       int
	waitCountAtomic atomic.Int64 // mirrors waitCount for lock-free HasWaiters

	nonceMu       sync.Mutex
	nonceInFlight map[queueengine.ClaimWorkNonceKey]chan struct{}
	unknownClaims *simplelru.LRU[queueengine.ClaimWorkNonceKey, int64]
}

func newNodeQueueWakeHub(clk sys.Clock) *nodeQueueWakeHub {
	if clk == nil {
		clk = sys.NewRealClock()
	}
	return &nodeQueueWakeHub{
		clock:         clk,
		closedCh:      make(chan struct{}),
		shardSeq:      make(map[uint32]uint64),
		nonceInFlight: make(map[queueengine.ClaimWorkNonceKey]chan struct{}),
	}
}

// Snapshot captures generation counters before scanning local primary queue
// shards so any readiness or topology transition during the scan prevents
// Wait from parking and losing a wake.
func (h *nodeQueueWakeHub) Snapshot(filter map[uint32]struct{}) nodeQueueWakeSnapshot {
	h.mu.Lock()
	snap := nodeQueueWakeSnapshot{
		globalSeq: h.globalSeq,
		topoSeq:   h.topoSeq,
	}
	if len(filter) > 0 {
		snap.shardSeqs = make(map[uint32]uint64, len(filter))
		for sid := range filter {
			snap.shardSeqs[sid] = h.shardSeq[sid]
		}
	}
	h.mu.Unlock()
	return snap
}

// SignalShard records readiness activity on shardID and wakes targeted FIFO
// waiters watching shardID. Negative wake counts (ReadyHub broadcast wakes such
// as NotifyExternalReady, ScopeUnpaused, or resync completion) intentionally
// wake 1 matching waiter rather than broadcasting to every parked executor so
// 100 parked RPCs never thundering-herd on one shard event; if multiple items
// or pointers are due, TryClaimWorkOnce cascades additional wakes via WakeOne.
func (h *nodeQueueWakeHub) SignalShard(shardID uint32, wake int) {
	if wake == 0 {
		return
	}
	count := wake
	if count < 0 {
		count = 1
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.globalSeq++
	if shardID != 0 {
		h.shardSeq[shardID]++
		h.lastHintSID = shardID
	}
	h.wakeMatchingLocked(shardID, count)
	h.mu.Unlock()
}

// NotifyTopologyChange wakes all parked waiters affected by a shard lifecycle
// transition (primary open/promotion, fence/step-down, unmount, or close) so
// waiters immediately refresh their active primary set and earliest wake timer
// or return PrimaryShardCount == 0 when a node drains.
func (h *nodeQueueWakeHub) NotifyTopologyChange(shardID uint32) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.globalSeq++
	h.topoSeq++
	if shardID != 0 {
		h.shardSeq[shardID]++
		h.lastHintSID = shardID
	}
	h.wakeAllMatchingLocked(shardID)
	h.mu.Unlock()
}

// WaiterCount returns the number of currently parked ClaimWorkNode callers.
func (h *nodeQueueWakeHub) WaiterCount() int {
	h.mu.Lock()
	n := h.waitCount
	h.mu.Unlock()
	return n
}

// HasWaiters reports whether at least one ClaimWorkNode caller is currently
// parked on this wake hub. Lock-free so ReadyHub can query it under ReadyHub.mu.
func (h *nodeQueueWakeHub) HasWaiters() bool {
	return h.waitCountAtomic.Load() > 0
}

// Close permanently closes the wake hub and unblocks every parked waiter.
func (h *nodeQueueWakeHub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.globalSeq++
	h.topoSeq++
	close(h.closedCh)
	h.wakeAllMatchingLocked(0)
	h.mu.Unlock()
}

var nodeQueueWaiterPool = sync.Pool{
	New: func() any {
		return &nodeQueueWaiter{ch: make(chan uint32, 1)}
	},
}

var nodeQueueTimerPool = sync.Pool{}

func acquireNodeQueueTimer(d time.Duration) *time.Timer {
	if v := nodeQueueTimerPool.Get(); v != nil {
		t := v.(*time.Timer)
		t.Reset(d)
		return t
	}
	return time.NewTimer(d)
}

// releaseNodeQueueTimer stops and recycles t into nodeQueueTimerPool.
// Omitting a manual drain of t.C relies on Go 1.23+ synchronous time.Timer
// Stop/Reset semantics (go.mod requires Go >= 1.23).
func releaseNodeQueueTimer(t *time.Timer) {
	t.Stop()
	nodeQueueTimerPool.Put(t)
}

func startClockWaitTimer(clk sys.Clock, d time.Duration) (<-chan struct{}, sys.Timer) {
	ch := make(chan struct{})
	var fireOnce sync.Once
	t := clk.AfterFunc(d, func() {
		fireOnce.Do(func() { close(ch) })
	})
	return ch, t
}

// Wait parks the calling goroutine (spawning zero extra goroutines) until a
// watched shard signals readiness, topology changes, wakeAtMS/timeout elapses
// on h.clock, ctx cancels, or the wake hub closes.
func (h *nodeQueueWakeHub) Wait(
	ctx context.Context,
	snap nodeQueueWakeSnapshot,
	filter map[uint32]struct{},
	nowMS int64,
	wakeAtMS int64,
	timeout time.Duration,
) (uint32, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	var (
		realTimer   *time.Timer
		realTimerCh <-chan time.Time
		simTimerCh  <-chan struct{}
		clkTimer    sys.Timer
		consumed    bool
	)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return 0, stqueue.ErrClosed
	}
	if changed, hint := h.hasChangedLocked(snap, filter); changed {
		h.mu.Unlock()
		return hint, nil
	}
	w := nodeQueueWaiterPool.Get().(*nodeQueueWaiter)
	w.filter = filter
	h.enqueueWaiterLocked(w)
	h.mu.Unlock()

	defer func() {
		if realTimer != nil {
			releaseNodeQueueTimer(realTimer)
		} else if clkTimer != nil {
			clkTimer.Stop()
		}
		h.mu.Lock()
		wasPopped := !w.linked
		wokenShard := w.wokenShard
		wokenAll := w.wokenAll
		w.done = true
		h.unlinkWaiterLocked(w)
		if !consumed && wasPopped && !wokenAll && wokenShard != 0 && !h.closed {
			// Pass the baton if a targeted shard wake popped this waiter right
			// as it exited due to timeout or cancellation without consuming it.
			h.wakeMatchingLocked(wokenShard, 1)
		}
		h.mu.Unlock()
		// w is now unlinked and unreachable from any wakeMatchingLocked or
		// wakeAllMatchingLocked call, so draining w.ch and recycling w is safe.
		select {
		case <-w.ch:
		default:
		}
		w.filter = nil
		w.done = false
		w.linked = false
		w.wokenShard = 0
		w.wokenAll = false
		w.prev = nil
		w.next = nil
		nodeQueueWaiterPool.Put(w)
	}()

	waitDur := timeout
	if wakeAtMS > 0 {
		if cur := h.clock.NowMS(); cur > nowMS {
			nowMS = cur
		}
		untilWake := time.Duration(wakeAtMS-nowMS) * time.Millisecond
		if untilWake < time.Millisecond {
			untilWake = time.Millisecond
		}
		if waitDur <= 0 || untilWake < waitDur {
			waitDur = untilWake
		}
	}

	if waitDur > 0 {
		if _, isReal := h.clock.(*sys.RealClock); isReal {
			realTimer = acquireNodeQueueTimer(waitDur)
			realTimerCh = realTimer.C
		} else {
			simTimerCh, clkTimer = startClockWaitTimer(h.clock, waitDur)
		}
	}

	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case hint := <-w.ch:
		h.mu.Lock()
		closed := h.closed
		h.mu.Unlock()
		if closed {
			return 0, stqueue.ErrClosed
		}
		consumed = true
		return hint, nil
	case <-realTimerCh:
		return 0, queueengine.ErrWaitTimeout
	case <-simTimerCh:
		return 0, queueengine.ErrWaitTimeout
	}
}

// AcquireNonce serializes concurrent ClaimWorkNode requests sharing the same
// (OwnerID, Seq) nonce on this node so retries wait for the in-flight attempt
// before consulting shard replay caches. Callers receiving nil error MUST call
// ReleaseNonce(key) via defer.
func (h *nodeQueueWakeHub) AcquireNonce(ctx context.Context, key queueengine.ClaimWorkNonceKey) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-h.closedCh:
			return stqueue.ErrClosed
		default:
		}

		h.nonceMu.Lock()
		if h.unknownClaims != nil {
			if until, ok := h.unknownClaims.Peek(key); ok {
				if h.clock.NowMS() < until {
					h.nonceMu.Unlock()
					return engine.ErrMutationOutcomeUnknown
				}
				h.unknownClaims.Remove(key)
			}
		}
		waitCh, busy := h.nonceInFlight[key]
		if !busy {
			h.nonceInFlight[key] = make(chan struct{})
			h.nonceMu.Unlock()
			return nil
		}
		h.nonceMu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		case <-h.closedCh:
			return stqueue.ErrClosed
		}
	}
}

// markUnknown keeps a retry on this node from claiming a sibling's item
// if the client loses the error reply.  the WAL can still commit the
// first lease without a response in the shard replay cache.
func (h *nodeQueueWakeHub) markUnknown(key queueengine.ClaimWorkNonceKey, ttlMS int64) {
	until := h.clock.NowMS() + ttlMS
	h.nonceMu.Lock()
	defer h.nonceMu.Unlock()
	if h.unknownClaims == nil {
		h.unknownClaims, _ = simplelru.NewLRU[queueengine.ClaimWorkNonceKey, int64](stqueue.DefaultClaimWorkReplayMaxEntries, nil)
	}
	h.unknownClaims.Add(key, until)
}

// ReleaseNonce releases singleflight ownership for key and wakes any concurrent
// waiters for the same nonce.
func (h *nodeQueueWakeHub) ReleaseNonce(key queueengine.ClaimWorkNonceKey) {
	h.nonceMu.Lock()
	ch, ok := h.nonceInFlight[key]
	if ok {
		delete(h.nonceInFlight, key)
	}
	h.nonceMu.Unlock()
	if ok {
		close(ch)
	}
}

func (h *nodeQueueWakeHub) hasChangedLocked(snap nodeQueueWakeSnapshot, filter map[uint32]struct{}) (bool, uint32) {
	if len(filter) == 0 {
		if h.globalSeq != snap.globalSeq {
			return true, h.lastHintSID
		}
		return false, 0
	}
	if h.topoSeq != snap.topoSeq {
		return true, 0
	}
	for sid, prev := range snap.shardSeqs {
		if h.shardSeq[sid] != prev {
			return true, sid
		}
	}
	return false, 0
}

func (h *nodeQueueWakeHub) enqueueWaiterLocked(w *nodeQueueWaiter) {
	w.prev = h.waitTail
	w.next = nil
	w.linked = true
	if h.waitTail != nil {
		h.waitTail.next = w
	} else {
		h.waitHead = w
	}
	h.waitTail = w
	h.waitCount++
	h.waitCountAtomic.Store(int64(h.waitCount))
}

func (h *nodeQueueWakeHub) unlinkWaiterLocked(w *nodeQueueWaiter) {
	if !w.linked {
		return
	}
	if w.prev != nil {
		w.prev.next = w.next
	} else {
		h.waitHead = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		h.waitTail = w.prev
	}
	w.prev = nil
	w.next = nil
	w.linked = false
	h.waitCount--
	h.waitCountAtomic.Store(int64(h.waitCount))
}

func (h *nodeQueueWakeHub) wakeMatchingLocked(shardID uint32, limit int) {
	if limit <= 0 || h.waitHead == nil {
		return
	}
	woken := 0
	for cur := h.waitHead; cur != nil && woken < limit; {
		next := cur.next
		if cur.done {
			h.unlinkWaiterLocked(cur)
			cur = next
			continue
		}
		if !cur.matches(shardID) {
			cur = next
			continue
		}
		h.unlinkWaiterLocked(cur)
		cur.done = true
		cur.wokenShard = shardID
		select {
		case cur.ch <- shardID:
		default:
		}
		woken++
		cur = next
	}
}

func (h *nodeQueueWakeHub) wakeAllMatchingLocked(shardID uint32) {
	for cur := h.waitHead; cur != nil; {
		next := cur.next
		if cur.done {
			h.unlinkWaiterLocked(cur)
			cur = next
			continue
		}
		if !cur.matches(shardID) {
			cur = next
			continue
		}
		h.unlinkWaiterLocked(cur)
		cur.done = true
		cur.wokenShard = shardID
		cur.wokenAll = true
		select {
		case cur.ch <- shardID:
		default:
		}
		cur = next
	}
}

// ClaimWorkNodeWaiters returns the number of currently parked ClaimWorkNode
// RPCs on this node.
func (n *Node) ClaimWorkNodeWaiters() int {
	if n == nil || n.queueWakeHub == nil {
		return 0
	}
	return n.queueWakeHub.WaiterCount()
}

// localPrimaryQueueShards returns a sorted slice of open primary Queue shards
// mounted on this node (optionally restricted to filter). It reads the
// lock-free replicas snapshot so Node.mu is never held while inspecting
// replicas, ReadyHubs, or Tables.
func (n *Node) localPrimaryQueueShards(filter map[uint32]struct{}) []*mountedShard {
	return n.appendLocalPrimaryQueueShards(nil, filter)
}

// appendLocalPrimaryQueueShards appends open primary Queue shards mounted on
// this node (sorted by shardID) onto dst. Callers passing a stack-backed slice
// avoid per-call slice heap allocations for nodes with <= cap(dst) local
// primary queue shards.
func (n *Node) appendLocalPrimaryQueueShards(dst []*mountedShard, filter map[uint32]struct{}) []*mountedShard {
	snapPtr := n.replicasSnap.Load()
	if snapPtr == nil || len(*snapPtr) == 0 {
		return dst
	}
	snap := *snapPtr
	start := len(dst)
	for sid, ms := range snap {
		if ms == nil || (ms.queue == nil && ms.queueGroup == nil) || ms.replica == nil {
			continue
		}
		if len(filter) > 0 {
			if _, ok := filter[sid]; !ok {
				continue
			}
		}
		if ms.replica.Mode() != ModePrimary || !ms.replica.IsOpen() {
			continue
		}
		if ms.queue != nil && ms.queue.IsFenced() {
			continue
		}
		if ms.queueGroup != nil && ms.queueGroup.IsFenced() {
			continue
		}
		if ms.replica.CheckPrimaryWrite() != nil {
			continue
		}
		dst = append(dst, ms)
	}
	primaries := dst[start:]
	if len(primaries) <= 16 {
		for i := 1; i < len(primaries); i++ {
			cur := primaries[i]
			j := i - 1
			for j >= 0 && primaries[j].shardID > cur.shardID {
				primaries[j+1] = primaries[j]
				j--
			}
			primaries[j+1] = cur
		}
	} else {
		slices.SortFunc(primaries, func(a, b *mountedShard) int {
			if a.shardID < b.shardID {
				return -1
			}
			if a.shardID > b.shardID {
				return 1
			}
			return 0
		})
	}
	return dst
}

// claimWorkNodeOrder reuses the private scan slice after nonce replay.
// each group rotates in shard order so a blocked shard does not give
// its turn to the same sibling.  a wake hint leads only its own group.
func claimWorkNodeOrder(primaries []*mountedShard, round uint64, hint uint32) iter.Seq[*mountedShard] {
	return func(yield func(*mountedShard) bool) {
		healthy := primaries[:0]
		var buf [4]*mountedShard
		blocked := buf[:0]
		for _, ms := range primaries {
			if ms.replica.Replicator().claimBackpressured() {
				blocked = append(blocked, ms)
			} else {
				healthy = append(healthy, ms)
			}
		}

		for _, group := range [2][]*mountedShard{healthy, blocked} {
			if len(group) == 0 {
				continue
			}
			if hint != 0 {
				for _, ms := range group {
					if ms.shardID == hint {
						if !yield(ms) {
							return
						}
						break
					}
				}
			}
			start := int(round % uint64(len(group)))
			for i := range group {
				ms := group[(start+i)%len(group)]
				if ms.shardID != hint && !yield(ms) {
					return
				}
			}
		}
	}
}

func isSkippableClaimWorkNodeShardErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, stqueue.ErrFenced) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, stqueue.ErrClosed) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, ErrReplicaClosed)
}

func (n *Node) handleQueueClaimWorkNode(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, clientRPCOutcome, error) {
	var zero16 [16]byte
	req, err := DecodeQueueClaimWorkNodeReq(payload)
	if err != nil {
		b, bp, encErr := encodeQueueClaimWorkNodeRespMaybePooled(poolResp, QueueClaimWorkNodeResp{Err: EncodeWireError(err)})
		decOut := queueDecodeErrOutcome(err)
		decOut.respBP = bp
		return msgID, b, decOut, encErr
	}
	out := newQueueOutcome(zero16, req.Req.OwnerID, int64(len(payload)))

	limit := n.cfg.ClaimWorkLimit
	if limit <= 0 {
		limit = DefaultClaimWorkLimit
	}
	if cur := n.claimWorkActive.Add(1); cur > int64(limit) {
		n.claimWorkActive.Add(-1)
		n.claimWorkRejected.Add(1)
		limitErr := fmt.Errorf("cluster: node ClaimWork limit %d exceeded: %w", limit, statestore.ErrLimitExceeded)
		out.wireErr = limitErr
		b, bp, encErr := encodeQueueClaimWorkNodeRespMaybePooled(poolResp, QueueClaimWorkNodeResp{
			Err: EncodeWireError(limitErr),
		})
		out.respBP = bp
		return msgID, b, out, encErr
	}
	defer n.claimWorkActive.Add(-1)

	encodeResp := func(resp stqueue.ClaimWorkNodeResp, winningMS *mountedShard, opErr error) (uint8, []byte, clientRPCOutcome, error) {
		out.ms = winningMS
		b, bp, encErr := encodeQueueClaimWorkNodeRespMaybePooled(poolResp, QueueClaimWorkNodeResp{
			Err:  EncodeWireError(opErr),
			Resp: resp,
		})
		if encErr == nil && opErr == nil && claimResponseTooLarge(len(b), len(resp.Resp.Items)) {
			releaseBinBuf(bp)
			bp = nil
			n.log().Warn("cluster: QueueClaimWorkNode response exceeded MaxQueueBulkResponseBytes",
				"node_id", n.cfg.NodeID,
				"shard_id", resp.ShardID,
				"encoded_bytes", len(b),
				"max_bytes", queueBulkResponseMaxBytes(),
			)
			n.releaseUnsentClaim(ctx, winningMS, queueengine.ClaimWorkNonceKey{OwnerID: req.Req.OwnerID, Seq: req.Req.Seq}, resp.Resp.Pointer, resp.Resp.Items)
			opErr = fmt.Errorf("cluster: QueueClaimWorkNode response size %d exceeds max bulk response size %d: %w",
				len(b), queueBulkResponseMaxBytes(), stqueue.ErrMutationOutcomeUnknown)
			b, bp, encErr = encodeQueueClaimWorkNodeRespMaybePooled(poolResp, QueueClaimWorkNodeResp{
				Err: EncodeWireError(opErr),
			})
		}
		out.respBP = bp
		out.wireErr = opErr
		if opErr == nil && len(resp.Resp.Items) > 0 {
			out.readBytes = int64(len(b))
			if sc := queueScopeFromPath(resp.Resp.Pointer.Scope); sc != zero16 {
				out.queueScope = sc
				out.hasQueueScope = true
			}
			if grp := queueNonZero16(resp.Resp.Items[0].GroupID, resp.Resp.Pointer.Scope.L4); grp != zero16 {
				out.queueGroup = grp
				out.hasQueueGroup = true
			}
		}
		return msgID, b, out, encErr
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, err)
	}
	if n.nodeCtx.Err() != nil || n.queueWakeHub == nil {
		return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, stqueue.ErrClosed)
	}

	cwReq := req.Req
	cwReq.Provisional = true // Cluster ClaimWork is always provisional on the wire.
	if cwReq.LeaseTTLMS <= 0 {
		cwReq.LeaseTTLMS = stqueue.DefaultProvisionalLeaseTTL.Milliseconds()
	}
	if cwReq.MaxItems <= 0 {
		cwReq.MaxItems = 1
	}

	var filter map[uint32]struct{}
	if len(cwReq.ShardIDs) > 0 {
		filter = make(map[uint32]struct{}, len(cwReq.ShardIDs))
		for _, sid := range cwReq.ShardIDs {
			filter[sid] = struct{}{}
		}
	}

	margin := stqueue.DefaultClaimWorkMargin
	maxParkSlice := stqueue.MaxClaimWorkParkSlice
	wait := cwReq.MaxWait
	if wait < 0 {
		wait = 0
	}
	if wait > maxParkSlice {
		wait = maxParkSlice
	}
	if wait > 0 && margin > 0 {
		if wait > margin {
			wait -= margin
		} else {
			wait = 0
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl) - margin
		if rem <= 0 {
			wait = 0
		} else if rem < wait {
			wait = rem
		}
	}

	noPark := wait <= 0
	parkDeadlineMono := n.clock.MonoNow() + wait

	hasNonce := cwReq.Seq != 0 && cwReq.OwnerID != zero16
	nonceKey := queueengine.ClaimWorkNonceKey{OwnerID: cwReq.OwnerID, Seq: cwReq.Seq}
	if hasNonce {
		if err := n.queueWakeHub.AcquireNonce(ctx, nonceKey); err != nil {
			return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, err)
		}
		defer n.queueWakeHub.ReleaseNonce(nonceKey)
	}

	finalCheck := noPark
	needReplayCheck := hasNonce
	var (
		lastReplayTopoSeq uint64
		hintShardID       uint32
		immediateRetries  int
	)

	var primariesBuf [16]*mountedShard
	var blockedBuf [16]*mountedShard

	for {
		if err := ctx.Err(); err != nil {
			return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, err)
		}
		if n.nodeCtx.Err() != nil {
			return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, stqueue.ErrClosed)
		}

		// Snapshot wake generations strictly before scanning local primaries so
		// any readiness/topology event racing our scan prevents Wait from parking.
		wakeSnap := n.queueWakeHub.Snapshot(filter)
		primaries := n.appendLocalPrimaryQueueShards(primariesBuf[:0], filter)
		primaryCount := uint32(len(primaries))

		// Run the cross-shard replay lookup on iteration 0, whenever topology
		// changed (wakeSnap.topoSeq != lastReplayTopoSeq), or if a shard was
		// skipped on the prior scan due to term/read recheck error. While we
		// hold node-level singleflight ownership for nonceKey with unchanged
		// topology, repeating this scan on every wake iteration only wastes CPU.
		if hasNonce && len(primaries) > 0 && (needReplayCheck || wakeSnap.topoSeq != lastReplayTopoSeq) {
			nowMS := n.clock.NowMS()
			allCheckedCleanly := true
			for _, ms := range primaries {
				if ms.queueGroup != nil {
					termBefore, termErr := ms.replica.CheckPrimaryReadTerm()
					if termErr != nil {
						allCheckedCleanly = false
						continue
					}
					if _, cached, hit := ms.queueGroup.lookupClaimReplayAcrossActivePartitions(nonceKey, nowMS); hit {
						if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
							allCheckedCleanly = false
							continue
						}
						wireClaimed := cached
						wireClaimed.Items = slices.Clone(cached.Items)
						for i := range wireClaimed.Items {
							wireClaimed.Items[i].LeaseToken = wireLeaseTokenFromQueueV2(ms.shardID, wireClaimed.Items[i].LeaseToken)
						}
						return encodeResp(stqueue.ClaimWorkNodeResp{
							ShardID:           ms.shardID,
							Resp:              wireClaimed,
							PrimaryShardCount: primaryCount,
						}, ms, nil)
					}
					continue
				}
				if replay := ms.queue.ClaimWorkReplay(); replay != nil {
					termBefore, termErr := ms.replica.CheckPrimaryReadTerm()
					if termErr != nil {
						allCheckedCleanly = false
						continue
					}
					if cached, hit := replay.Lookup(nonceKey, nowMS); hit {
						if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
							allCheckedCleanly = false
							continue
						}
						return encodeResp(stqueue.ClaimWorkNodeResp{
							ShardID:           ms.shardID,
							Resp:              cached,
							PrimaryShardCount: primaryCount,
						}, ms, nil)
					}
				}
			}
			if allCheckedCleanly {
				needReplayCheck = false
				lastReplayTopoSeq = wakeSnap.topoSeq
			}
		}

		if primaryCount == 0 {
			// Node currently hosts no matching open primary Queue shards; return
			// immediately so clients refresh routing instead of parking on a
			// drained node.
			return encodeResp(stqueue.ClaimWorkNodeResp{
				ShardID:           0,
				NextWakeMS:        0,
				PrimaryShardCount: 0,
			}, nil, nil)
		}

		var round uint64
		if primaryCount > 1 {
			round = n.claimWorkNodeRR.Add(1)
		}
		hint := hintShardID
		hintShardID = 0

		var (
			earliestWakeMS    int64
			anyImmediateRetry bool
			erroredShards     int
			lastOverloadErr   error
		)

		// Partition primaries into healthy and backpressured groups in place
		// (matching claimWorkNodeOrder) without allocating an iterator closure.
		healthy := primaries[:0]
		blocked := blockedBuf[:0]
		for _, ms := range primaries {
			if ms.replica.Replicator().claimBackpressured() {
				blocked = append(blocked, ms)
			} else {
				healthy = append(healthy, ms)
			}
		}

		for g := 0; g < 2; g++ {
			group := healthy
			if g == 1 {
				group = blocked
			}
			if len(group) == 0 {
				continue
			}
			if hint != 0 {
				for _, ms := range group {
					if ms.shardID == hint {
						claimed, ok, nextWake, retryImm, overloadErr, fatalErr := n.tryClaimWorkNodeShard(ctx, ms, &cwReq, hasNonce, nonceKey)
						if fatalErr != nil {
							return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, fatalErr)
						}
						if ok {
							return encodeResp(stqueue.ClaimWorkNodeResp{
								ShardID:           ms.shardID,
								Resp:              claimed,
								PrimaryShardCount: primaryCount,
							}, ms, nil)
						}
						if overloadErr != nil {
							erroredShards++
							lastOverloadErr = overloadErr
						}
						if nextWake > 0 && (earliestWakeMS == 0 || nextWake < earliestWakeMS) {
							earliestWakeMS = nextWake
						}
						if retryImm {
							anyImmediateRetry = true
						}
						break
					}
				}
			}
			start := int(round % uint64(len(group)))
			for i := range group {
				ms := group[(start+i)%len(group)]
				if ms.shardID == hint {
					continue
				}
				claimed, ok, nextWake, retryImm, overloadErr, fatalErr := n.tryClaimWorkNodeShard(ctx, ms, &cwReq, hasNonce, nonceKey)
				if fatalErr != nil {
					return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, fatalErr)
				}
				if ok {
					return encodeResp(stqueue.ClaimWorkNodeResp{
						ShardID:           ms.shardID,
						Resp:              claimed,
						PrimaryShardCount: primaryCount,
					}, ms, nil)
				}
				if overloadErr != nil {
					erroredShards++
					lastOverloadErr = overloadErr
				}
				if nextWake > 0 && (earliestWakeMS == 0 || nextWake < earliestWakeMS) {
					earliestWakeMS = nextWake
				}
				if retryImm {
					anyImmediateRetry = true
				}
			}
		}

		if erroredShards == int(primaryCount) && lastOverloadErr != nil {
			return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, lastOverloadErr)
		}

		if finalCheck {
			return encodeResp(stqueue.ClaimWorkNodeResp{
				ShardID:           0,
				NextWakeMS:        earliestWakeMS,
				PrimaryShardCount: primaryCount,
			}, nil, nil)
		}

		rem := parkDeadlineMono - n.clock.MonoNow()
		if rem <= 0 {
			return encodeResp(stqueue.ClaimWorkNodeResp{
				ShardID:           0,
				NextWakeMS:        earliestWakeMS,
				PrimaryShardCount: primaryCount,
			}, nil, nil)
		}

		if anyImmediateRetry && immediateRetries < 2 {
			immediateRetries++
			continue
		}
		immediateRetries = 0

		wokenHint, waitErr := n.queueWakeHub.Wait(ctx, wakeSnap, filter, n.clock.NowMS(), earliestWakeMS, rem)
		if waitErr != nil {
			if errors.Is(waitErr, queueengine.ErrWaitTimeout) {
				if n.clock.MonoNow() >= parkDeadlineMono {
					finalCheck = true
				}
				continue
			}
			return encodeResp(stqueue.ClaimWorkNodeResp{}, nil, waitErr)
		}
		hintShardID = wokenHint
	}
}

func (n *Node) tryClaimWorkNodeShard(
	ctx context.Context,
	ms *mountedShard,
	cwReq *stqueue.ClaimWorkNodeReq,
	hasNonce bool,
	nonceKey queueengine.ClaimWorkNonceKey,
) (claimed stqueue.ClaimWorkResp, ok bool, nextWakeMS int64, immediateRetry bool, overloadErr error, fatalErr error) {
	if ms.queueGroup != nil {
		return n.tryClaimWorkNodeQueueGroup(ctx, ms, cwReq, hasNonce, nonceKey)
	}
	// a parked caller can miss recovery if the only ready pointer
	// was already due when another caller took the probe.
	if rep := ms.replica.Replicator(); rep.claimBackpressured() {
		if !rep.claimProbe.CompareAndSwap(false, true) {
			retryMS := n.clock.NowMS() + claimWorkLimitBaseBackoff.Milliseconds()
			return stqueue.ClaimWorkResp{}, false, retryMS, false, statestore.ErrLimitExceeded, nil
		}
		defer rep.claimProbe.Store(false)
	}
	termBefore, termErr := ms.replica.CheckPrimaryReadTerm()
	if termErr != nil {
		return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
	}
	singleReq := stqueue.ClaimWorkReq{
		OwnerID:     cwReq.OwnerID,
		Seq:         cwReq.Seq,
		ClientID:    cwReq.ClientID,
		MaxItems:    cwReq.MaxItems,
		LeaseTTLMS:  cwReq.LeaseTTLMS,
		Provisional: true,
		LookaheadMS: cwReq.LookaheadMS,
		MaxWait:     0,
		ShardID:     ms.shardID,
	}
	tryRes, tryErr := queueengine.TryClaimWorkOnce(ctx, queueengine.ClaimWorkDeps{
		Clock:                             n.clock,
		Hub:                               ms.queue.ReadyHub(),
		TablePinner:                       ms.queue,
		HasMaterializablePendingFinalizes: ms.hasMaterializablePendingFinalizesFn(),
		FenceCh:                           ms.queue.FenceCh(),
		CheckPrimaryWrite:                 ms.primaryWriteCheckFn(),
		ReadTermVerifier:                  ms,
		ReadTermBefore:                    termBefore,
		Replay:                            ms.queue.ClaimWorkReplay(),
		TriggerRotateProbe:                ms.queueRotateTrigger,
	}, singleReq)
	if tryErr != nil {
		// a staged claim can wrap a fence or overload error.  the
		// same nonce must never start a second claim on a sibling.
		if errors.Is(tryErr, stqueue.ErrMutationOutcomeUnknown) || errors.Is(tryErr, engine.ErrMutationOutcomeUnknown) {
			if hasNonce {
				n.queueWakeHub.markUnknown(nonceKey, cwReq.LeaseTTLMS)
			}
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, tryErr
		}
		if ctx.Err() != nil {
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, ctx.Err()
		}
		if isSkippableClaimWorkNodeShardErr(tryErr) {
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
		}
		if errors.Is(tryErr, stqueue.ErrOverlayFull) || errors.Is(tryErr, stqueue.ErrArenaFull) {
			return stqueue.ClaimWorkResp{}, false, 0, false, tryErr, nil
		}
		return stqueue.ClaimWorkResp{}, false, 0, false, nil, tryErr
	}
	if len(tryRes.Resp.Items) > 0 {
		if rErr := recheckRead(ms, termBefore, nil); rErr != nil {
			releaseVolatileTokensPinned(ms.queue, tryRes.Resp.Pointer, tryRes.Resp.Items)
			return stqueue.ClaimWorkResp{}, false, 0, false, nil, nil
		}
		return tryRes.Resp, true, 0, false, nil, nil
	}
	return stqueue.ClaimWorkResp{}, false, tryRes.NextWakeMS, tryRes.ShouldRetryImmediate, nil, nil
}

func releaseVolatileTokensPinned(qs *QueueShard, ptr stqueue.PointerKey, items []stqueue.ClaimedItem) {
	qTbl, err := qs.AcquireTable()
	if err != nil {
		return
	}
	defer func() {
		_ = qs.ReleaseTable(nil)
	}()
	qTbl.ReleaseVolatileTokens(ptr, items)
}
