package cluster

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

// serverPipeline is how many answered batches of one shard on one client stream
// may wait for their commit before the reader applies backpressure.
const (
	serverPipeline = 64
	// ackDeferDelay is how long the server waits to piggyback an empty
	// RequestFrame Ack onto a shard waiter's ResponseFrame before flushing an
	// Ack-only frame.  Normal writes finish in ~30-50us so nearly all Acks
	// piggyback (halving server writes/TLS records), while a stalled shard
	// still releases client flow control within 1ms.
	ackDeferDelay = time.Millisecond
	// maxWriterQueuedResps caps unsent responses buffered for a single client
	// stream.  Healthy clients bound in-flight requests well below this limit,
	// so hitting it means the peer is sending requests without reading replies;
	// the stream is closed to prevent unbounded server memory growth.
	maxWriterQueuedResps = 16_384
)

// streamWriter serializes ResponseFrame sends on one client stream so the
// request reader (onRequests) never blocks on TCP/TLS writes or write-lock
// contention, coalesces concurrent shard responses, and piggybacks frame Acks
// onto response frames whenever possible.
type streamWriter struct {
	s      Stream
	cancel context.CancelFunc

	mu          sync.Mutex
	resps       []Response
	pendingAcks int
	closed      bool
	wake        chan struct{}
	done        chan struct{}
}

func newStreamWriter(s Stream, cancel context.CancelFunc) *streamWriter {
	w := &streamWriter{
		s:      s,
		cancel: cancel,
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *streamWriter) enqueue(resps []Response, ack bool) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if len(w.resps)+len(resps) > maxWriterQueuedResps {
		w.closed = true
		w.resps = nil
		w.pendingAcks = 0
		w.mu.Unlock()
		w.cancel()
		select {
		case w.wake <- struct{}{}:
		default:
		}
		return
	}
	if len(resps) > 0 {
		w.resps = append(w.resps, resps...)
	}
	if ack {
		w.pendingAcks++
	}
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *streamWriter) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
	<-w.done
}

func (w *streamWriter) abort() {
	w.mu.Lock()
	w.closed = true
	w.resps = nil
	w.pendingAcks = 0
	w.mu.Unlock()
	w.cancel()
}

func (w *streamWriter) run() {
	defer close(w.done)
	var (
		ackTimer *time.Timer
		ackC     <-chan time.Time
	)
	stopTimer := func() {
		if ackTimer != nil {
			ackTimer.Stop()
		}
		ackC = nil
	}
	defer stopTimer()

	for {
		w.mu.Lock()
		if w.closed {
			w.resps = nil
			w.pendingAcks = 0
			w.mu.Unlock()
			return
		}
		if len(w.resps) > 0 {
			// Detach the slice without reusing its backing array so zero-copy
			// in-memory transports cannot observe mutations after Send.
			batch := w.resps
			w.resps = nil
			ack := false
			if w.pendingAcks > 0 {
				w.pendingAcks--
				ack = true
			}
			moreAcks := w.pendingAcks > 0
			w.mu.Unlock()

			if !moreAcks {
				stopTimer()
			}
			if err := w.s.Send(ResponseFrame{Ack: ack, Resps: batch}); err != nil {
				w.abort()
				return
			}
			continue
		}
		pending := w.pendingAcks
		w.mu.Unlock()

		if pending == 0 {
			stopTimer()
			<-w.wake
			continue
		}

		if ackC == nil {
			if ackTimer == nil {
				ackTimer = time.NewTimer(ackDeferDelay)
			} else {
				ackTimer.Reset(ackDeferDelay)
			}
			ackC = ackTimer.C
		}
		select {
		case <-w.wake:
		case <-ackC:
			ackC = nil
			w.mu.Lock()
			if w.closed {
				w.resps = nil
				w.pendingAcks = 0
				w.mu.Unlock()
				return
			}
			if len(w.resps) > 0 {
				w.mu.Unlock()
				continue
			}
			n := w.pendingAcks
			w.pendingAcks = 0
			w.mu.Unlock()
			for range n {
				if err := w.s.Send(ResponseFrame{Ack: true}); err != nil {
					w.abort()
					return
				}
			}
		}
	}
}

// shardWork is the waiting requests of one shard from a single RequestFrame.
// classes is the set of request classes in resps and start is when the
// frame arrived.
type shardWork struct {
	resps   []Response
	pend    memory.Pending
	classes uint64
	start   time.Time
}

// shardBatch collects waiting responses and their commit handles for one shard
// while a RequestFrame is being served.
type shardBatch struct {
	resps   []Response
	pend    memory.Pending
	ctx     context.Context
	classes uint64
	touched bool
	used    bool
}

// track counts a client stream handler in the node's wait group.  it is
// false once the node is closed.
func (n *Node) track() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return false
	}
	n.wg.Add(1)
	return true
}

// onTable answers one TableRequest and closes the stream.
func (n *Node) onTable(_ Message, s Stream) {
	if !n.track() {
		_ = s.Close()
		return
	}
	defer n.wg.Done()
	stop := context.AfterFunc(n.ctx, func() { _ = s.Close() })
	defer stop()
	_ = s.Send(TableReply{Table: n.table.Load()})
	_ = s.Close()
}

// onRequests serves one client stream.  this goroutine reads frames and runs
// their requests.  responses that do not wait for a follower (reads, primary
// level writes, denials, errors) are sent immediately.  waiting responses are
// grouped by shard and handed to a per-shard waiter goroutine, so a slow or
// stalled shard never head-of-line blocks other shards or non-waiting ops on
// the same stream.  the client matches responses by Request.ID.
func (n *Node) onRequests(first Message, s Stream) {
	if !n.track() {
		_ = s.Close()
		return
	}
	defer n.wg.Done()
	ctx, cancel := context.WithCancel(n.ctx)
	defer cancel()
	// the close ends a blocked Recv or Send when the node stops.
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()

	nm := &n.metrics
	nm.streams.Add(1)
	defer nm.streams.Add(-1)

	var wg sync.WaitGroup
	var shardChs []chan *shardWork
	var batches []shardBatch
	var touchedShards []int
	var tally requestTally
	writer := newStreamWriter(s, cancel)

	defer func() {
		// Cancel ctx and close s first so blocked shard waiters
		// (sw.pend.Wait) and a blocked streamWriter.Send unblock immediately
		// rather than hanging wg.Wait() / writer.close().
		cancel()
		_ = s.Close()
		for _, ch := range shardChs {
			if ch != nil {
				close(ch)
			}
		}
		wg.Wait()
		writer.close()
	}()
	// the stop runs before the deferred wait above.  that wait can block on
	// a shard waiter, and the node would then never stop.
	defer crashOnPanic(n.logr, "the request handler")

	sendResp := func(ack bool, resps []Response) {
		writer.enqueue(resps, ack)
	}

	getShardCh := func(shard int) chan *shardWork {
		if shard >= len(shardChs) {
			grown := make([]chan *shardWork, shard+1)
			copy(grown, shardChs)
			shardChs = grown
		}
		ch := shardChs[shard]
		if ch != nil {
			return ch
		}
		ch = make(chan *shardWork, serverPipeline)
		shardChs[shard] = ch
		wg.Add(1)
		go func(shard int, ch <-chan *shardWork) {
			defer wg.Done()
			defer crashOnPanic(n.logr, "a shard waiter")
			for sw := range ch {
				waited := 0
				if err := sw.pend.Wait(ctx); err != nil {
					n.failShard(sw.resps, shard, err)
					waited = 1
				}
				sendResp(false, sw.resps)
				nm.answered(sw.classes, sw.start, len(sw.resps), waited)
			}
		}(shard, ch)
		return ch
	}

	m := first
	for {
		frame, ok := m.(RequestFrame)
		if !ok {
			break
		}
		tbl := n.table.Load()
		if len(batches) < len(tbl.Shards) {
			batches = make([]shardBatch, len(tbl.Shards))
		}
		touchedShards = touchedShards[:0]
		var fast []Response
		var fastClasses uint64
		start := time.Now()
		nm.frameSize.Observe(metrics.ConstraintStoreFrameBoundaries, int64(len(frame.Reqs)))
		nm.inFlight.Add(int64(len(frame.Reqs)))

		for i := range frame.Reqs {
			var resp Response
			q := &frame.Reqs[i]
			shard, waits := n.serve(ctx, tbl, batches, &resp, q)
			class := requestClass(q)
			tally.add(class, responseResult(&resp))
			if shard >= 0 && shard < len(batches) {
				b := &batches[shard]
				if !b.touched {
					b.touched = true
					touchedShards = append(touchedShards, shard)
				}
				if waits {
					b.used = true
					b.classes |= 1 << class
					b.resps = append(b.resps, resp)
					continue
				}
			}
			fastClasses |= 1 << class
			fast = append(fast, resp)
		}

		// always acknowledge the RequestFrame once (piggybacking any
		// non-waiting responses) so the client can bound in-flight frames
		// through the server reader without a stalled shard blocking the stream.
		sendResp(true, fast)
		nm.answered(fastClasses, start, len(fast), -1)
		tally.flush(nm)
		for _, shard := range touchedShards {
			b := &batches[shard]
			b.touched = false
			if !b.used {
				// discard any commit handle added by an op that returned
				// waits=false (e.g. a grant whose lifecycle hook failed) so
				// it cannot attach to a later unrelated request.
				b.pend.Reset()
				continue
			}
			sw := &shardWork{
				resps:   b.resps,
				classes: b.classes,
				start:   start,
			}
			b.pend.MoveTo(&sw.pend)
			b.resps = nil
			b.used = false
			b.classes = 0
			select {
			case getShardCh(shard) <- sw:
			case <-ctx.Done():
				nm.inFlight.Add(-int64(len(sw.resps)))
			}
		}

		var err error
		if m, err = s.Recv(); err != nil {
			break
		}
	}
}

// serve runs one request and fills resp.  a mutation goes to the open primary
// of the account's shard.  a read is also served by a follower.  it returns
// the shard and whether resp must wait for that shard's commit handle.
func (n *Node) serve(base context.Context, tbl *Table, batches []shardBatch, p *Response, q *Request) (shard int, waits bool) {
	p.ID = q.ID
	if q.Op == OpAddLeaseConstraints && tbl.ActiveProtocol() < leaseConstraintsProtocol {
		p.Err = &ResponseError{Message: constraintapi.ErrAddLeaseConstraintsUnsupported.Error()}
		return -1, false
	}
	account, ok := q.account()
	if !ok {
		p.Err = &ResponseError{Message: "cluster: request has no body for its op"}
		return -1, false
	}
	shard = tbl.ShardOf(account)
	mgr, err := n.Primary(shard)
	if err != nil && (q.Op == OpCheck || q.Op == OpGetCapacity) {
		mgr = n.Replica(shard)
	}
	if mgr == nil {
		p.Err = responseError(err)
		return shard, false
	}
	b := &batches[shard]
	if b.ctx == nil {
		b.ctx = memory.WithPending(base, &b.pend)
	}
	ctx := b.ctx

	respErr := func(err error) *ResponseError {
		e := responseError(err)
		if e.NotPrimary == nil && errors.Is(err, memory.ErrFenced) {
			e.Retryable = true
			// the client retries only on NotPrimary.  this node can be the
			// primary again by now, and the caller then gets ErrFenced.
			e.NotPrimary = &NotPrimaryError{
				Shard:   shard,
				Version: tbl.Version,
			}
			var np *NotPrimaryError
			if _, perr := n.Primary(shard); errors.As(perr, &np) {
				e.NotPrimary = np
			}
		}
		return e
	}

	switch q.Op {
	case OpAcquire:
		resp, ierr := mgr.Acquire(ctx, q.Acquire)
		if ierr != nil {
			p.Err = respErr(ierr)
			return shard, false
		}
		p.Acquire = resp
		waits = len(resp.Leases) > 0 && q.Acquire.CommitLevel != constraintapi.CommitLevelPrimary
	case OpExtend:
		resp, ierr := mgr.ExtendLease(ctx, q.Extend)
		if ierr != nil {
			p.Err = respErr(ierr)
			return shard, false
		}
		p.Extend = resp
		waits = resp.LeaseID != nil && q.Extend.CommitLevel != constraintapi.CommitLevelPrimary
	case OpAddLeaseConstraints:
		resp, exhausted, ierr := mgr.AddLeaseConstraints(ctx, q.Extend, q.LeaseConstraints)
		if ierr != nil {
			p.Err = respErr(ierr)
			return shard, false
		}
		p.Extend = resp
		p.ExhaustedLeaseConstraints = exhausted
		waits = resp.LeaseID != nil && q.Extend.CommitLevel != constraintapi.CommitLevelPrimary
	case OpRelease:
		resp, ierr := mgr.Release(ctx, q.Release)
		if ierr != nil {
			p.Err = respErr(ierr)
			return shard, false
		}
		p.Release = resp
		waits = q.Release.CommitLevel >= constraintapi.CommitLevelTwo
	case OpCheck:
		resp, uerr, ierr := mgr.Check(ctx, q.Check)
		switch {
		case ierr != nil:
			p.Err = respErr(ierr)
		case uerr != nil:
			p.Err = responseError(uerr)
			p.Err.User = true
		default:
			p.Check = resp
		}
	case OpSetCapacity:
		a := q.Semaphore
		res, err := mgr.SetCapacity(ctx, a.AccountID, a.Name, a.IdempotencyKey, a.Value)
		if err != nil {
			p.Err = respErr(err)
			return shard, false
		}
		p.Semaphore = &SemaphoreResult{
			Applied:  res.Applied,
			Capacity: res.Capacity,
		}
		waits = true
	case OpAdjustCapacity:
		a := q.Semaphore
		res, err := mgr.AdjustCapacity(ctx, a.AccountID, a.Name, a.IdempotencyKey, a.Value)
		if err != nil {
			p.Err = respErr(err)
			return shard, false
		}
		p.Semaphore = &SemaphoreResult{
			Applied:  res.Applied,
			Capacity: res.Capacity,
		}
		waits = true
	case OpGetCapacity:
		a := q.Semaphore
		capacity, usage, err := mgr.GetCapacity(ctx, a.AccountID, a.Name, a.EvaluatedKeyHash)
		if err != nil {
			p.Err = respErr(err)
			return shard, false
		}
		p.Semaphore = &SemaphoreResult{
			Capacity: capacity,
			Usage:    usage,
		}
	case OpReleaseSemaphore:
		a := q.Semaphore
		if err := mgr.ReleaseSemaphore(ctx, a.AccountID, a.Name, a.EvaluatedKeyHash, a.IdempotencyKey, a.Value); err != nil {
			p.Err = respErr(err)
			return shard, false
		}
		p.Semaphore = &SemaphoreResult{Applied: true}
		waits = true
	default:
		p.Err = &ResponseError{Message: "cluster: unknown op"}
	}
	return shard, waits
}

// failShard replaces every waiting response of shard with a retryable error.
// the change is on this node and may be on a follower, so the caller retries.
func (n *Node) failShard(resps []Response, shard int, err error) {
	e := responseError(err)
	e.Retryable = true
	if e.NotPrimary == nil && errors.Is(err, ErrNotPrimary) {
		var np *NotPrimaryError
		if _, perr := n.Primary(shard); errors.As(perr, &np) {
			e.NotPrimary = np
		}
	}
	for i := range resps {
		resps[i] = Response{
			ID:  resps[i].ID,
			Err: e,
		}
	}
}

// responseError turns a server side error into its wire form.
func responseError(err error) *ResponseError {
	e := &ResponseError{Message: err.Error()}
	var r interface{ Retryable() bool }
	if errors.As(err, &r) {
		e.Retryable = r.Retryable()
	}
	var np *NotPrimaryError
	if errors.As(err, &np) {
		e.NotPrimary = np
		e.Retryable = true
	}
	return e
}
