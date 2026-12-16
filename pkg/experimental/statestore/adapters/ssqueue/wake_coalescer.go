package ssqueue

import (
	"context"
	"sync"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const wakeCoalescerRPCTimeout = 5 * time.Second

type wakeFlight struct {
	dirty     bool
	coalesced bool
}

// wakeCoalescer performs lock-safe per-L4 single-flight WakeGroup coalescing
// with at most one trailing re-run per Wake call.
//
// When a WakeGroup RPC for an L4 scope is already in flight, concurrent callers
// for the same L4 mark the flight dirty and return immediately. Once the active
// RPC completes, the initiating caller clears dirty and executes at most one
// trailing WakeGroup pass (bounded to 2 RPCs total per Wake call so no single
// goroutine can be pinned indefinitely on a hot L4 scope).
//
// Zero background goroutines are spawned: work runs synchronously on the
// initiating caller's goroutine, the zero value is ready to use, and Close
// cancels and waits for all in-flight WakeGroup RPCs to drain cleanly.
type wakeCoalescer struct {
	mu          sync.Mutex
	inFlight    map[[16]byte]*wakeFlight
	closeCtx    context.Context
	closeCancel context.CancelFunc
	closed      bool
	wg          sync.WaitGroup
}

// Close cancels all in-flight WakeGroup RPCs, suppresses future wakes and
// trailing re-runs, and waits for in-flight RPCs to drain.
func (c *wakeCoalescer) Close() {
	c.mu.Lock()
	c.closed = true
	cancel := c.closeCancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
}

// Wake coalesces best-effort WakeGroup calls for scopeL4 on client.
func (c *wakeCoalescer) Wake(ctx context.Context, client QueueClient, scopeL4 [16]byte) {
	if client == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if f, ok := c.inFlight[scopeL4]; ok {
		f.dirty = true
		f.coalesced = true
		c.mu.Unlock()
		return
	}
	if c.closeCtx == nil {
		c.closeCtx, c.closeCancel = context.WithCancel(context.Background())
	}
	baseCtx := c.closeCtx
	if c.inFlight == nil {
		c.inFlight = make(map[[16]byte]*wakeFlight)
	}
	f := &wakeFlight{}
	c.inFlight[scopeL4] = f
	c.wg.Add(1)
	c.mu.Unlock()

	deleted := false
	defer func() {
		if !deleted {
			c.mu.Lock()
			if c.inFlight[scopeL4] == f {
				delete(c.inFlight, scopeL4)
			}
			c.mu.Unlock()
		}
		c.wg.Done()
	}()

	// Pass 1: initial WakeGroup RPC. Respect caller ctx cancellation unless
	// another caller has coalesced into this flight, plus always bound by
	// closeCtx and wakeCoalescerRPCTimeout.
	rpcCtx, rpcCancel := context.WithTimeout(baseCtx, wakeCoalescerRPCTimeout)
	var stopCaller func() bool
	if ctx.Done() != nil {
		stopCaller = context.AfterFunc(ctx, func() {
			c.mu.Lock()
			coalesced := f.coalesced
			c.mu.Unlock()
			if !coalesced {
				rpcCancel()
			}
		})
	}
	_ = client.WakeGroup(rpcCtx, stqueue.WakeGroupReq{
		GroupScope: scopeL4,
	})
	if stopCaller != nil {
		stopCaller()
	}
	rpcCancel()

	c.mu.Lock()
	runTrailing := f.dirty && !c.closed
	if !runTrailing {
		delete(c.inFlight, scopeL4)
		deleted = true
	} else {
		f.dirty = false
	}
	c.mu.Unlock()

	if !runTrailing {
		return
	}

	// Pass 2: at most one trailing WakeGroup RPC per Wake call, derived from
	// closeCtx with a bounded timeout so short-lived request contexts from
	// coalesced callers cannot drop the trailing wake. After Pass 2 finishes,
	// always release the slot so no single caller goroutine can be pinned
	// indefinitely on a hot L4 scope.
	trailCtx, trailCancel := context.WithTimeout(baseCtx, wakeCoalescerRPCTimeout)
	_ = client.WakeGroup(trailCtx, stqueue.WakeGroupReq{
		GroupScope: scopeL4,
	})
	trailCancel()

	c.mu.Lock()
	if c.inFlight[scopeL4] == f {
		delete(c.inFlight, scopeL4)
	}
	deleted = true
	c.mu.Unlock()
}
