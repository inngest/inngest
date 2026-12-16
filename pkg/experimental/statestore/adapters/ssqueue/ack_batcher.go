package ssqueue

import (
	"context"
	"fmt"
	"sync"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

type ackEntry struct {
	req   stqueue.AckLeaseReq
	ctx   context.Context
	resCh chan error
}

// ackBatcher coalesces concurrent Shard.Dequeue lease acknowledgments into
// AckLeaseBatch RPCs using on-demand timers (zero idle goroutines when empty;
// no Close required).
type ackBatcher struct {
	client   QueueClient
	maxBatch int
	window   time.Duration

	mu      sync.Mutex
	pending []*ackEntry
	timer   *time.Timer
	gen     uint64
}

func newAckBatcher(client QueueClient, maxBatch int, window time.Duration) *ackBatcher {
	if maxBatch > stqueue.MaxLeaseBatchItems {
		maxBatch = stqueue.MaxLeaseBatchItems
	}
	return &ackBatcher{
		client:   client,
		maxBatch: maxBatch,
		window:   window,
	}
}

// Ack submits req for micro-batched acknowledgment and waits for its exact
// per-item outcome or ctx cancellation.
func (b *ackBatcher) Ack(ctx context.Context, req stqueue.AckLeaseReq) error {
	if b.maxBatch <= 1 || b.window <= 0 {
		return b.client.AckLease(ctx, req)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	entry := &ackEntry{
		req:   req,
		ctx:   ctx,
		resCh: make(chan error, 1),
	}

	var toFlush []*ackEntry
	b.mu.Lock()
	b.pending = append(b.pending, entry)
	if len(b.pending) >= b.maxBatch {
		toFlush = b.popConflictFreeBatchLocked()
		b.reconcileTimerLocked()
	} else if b.timer == nil {
		b.armTimerLocked()
	}
	b.mu.Unlock()

	if len(toFlush) > 0 {
		// Dispatch on a transient goroutine so all callers (including the
		// batch-triggering caller) can still unblock independently on ctx.Done().
		go b.flushBatch(toFlush)
	}

	select {
	case err := <-entry.resCh:
		return err
	case <-ctx.Done():
		if b.removePending(entry) {
			return ctx.Err()
		}
		select {
		case err := <-entry.resCh:
			return err
		default:
			return ctx.Err()
		}
	}
}

func (b *ackBatcher) removePending(target *ackEntry) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, e := range b.pending {
		if e == target {
			copy(b.pending[i:], b.pending[i+1:])
			b.pending[len(b.pending)-1] = nil
			b.pending = b.pending[:len(b.pending)-1]
			if len(b.pending) == 0 && b.timer != nil {
				b.timer.Stop()
				b.timer = nil
				b.gen++
			}
			return true
		}
	}
	return false
}

// popConflictFreeBatchLocked extracts up to b.maxBatch live entries with
// unique ItemIDHash values (Table.AckLeaseBatch rejects duplicate ItemIDHash
// within a single batch with ErrInvalidArg). Pre-canceled entries are resolved
// immediately and skipped; colliding or excess entries remain in b.pending.
func (b *ackBatcher) popConflictFreeBatchLocked() []*ackEntry {
	if len(b.pending) == 0 {
		return nil
	}
	capHint := min(len(b.pending), b.maxBatch)
	batch := make([]*ackEntry, 0, capHint)
	seen := make(map[stqueue.ItemKey]struct{}, capHint)
	var remaining []*ackEntry

	for _, e := range b.pending {
		if err := e.ctx.Err(); err != nil {
			e.resCh <- err
			continue
		}
		if len(batch) < b.maxBatch {
			if _, dup := seen[e.req.ItemIDHash]; !dup {
				seen[e.req.ItemIDHash] = struct{}{}
				batch = append(batch, e)
				continue
			}
		}
		remaining = append(remaining, e)
	}
	b.pending = remaining
	return batch
}

func (b *ackBatcher) armTimerLocked() {
	gen := b.gen
	b.timer = time.AfterFunc(b.window, func() {
		b.onTimer(gen)
	})
}

func (b *ackBatcher) reconcileTimerLocked() {
	if len(b.pending) == 0 {
		if b.timer != nil {
			b.timer.Stop()
			b.timer = nil
			b.gen++
		}
		return
	}
	// Preserve an already-armed timer so deferred duplicate entries flush within
	// the original linger window instead of resetting and risking starvation.
	if b.timer == nil {
		b.armTimerLocked()
	}
}

func (b *ackBatcher) onTimer(gen uint64) {
	b.mu.Lock()
	if b.gen != gen {
		b.mu.Unlock()
		return
	}
	b.timer = nil
	b.gen++

	var batches [][]*ackEntry
	for len(b.pending) > 0 {
		batch := b.popConflictFreeBatchLocked()
		if len(batch) > 0 {
			batches = append(batches, batch)
		}
	}
	b.mu.Unlock()

	for _, batch := range batches {
		b.flushBatch(batch)
	}
}

func (b *ackBatcher) flushBatch(batch []*ackEntry) {
	if len(batch) == 0 {
		return
	}

	// Single-item flush uses AckLease directly: identical RPC/WAL cost (1 each)
	// while preserving single-caller context propagation and compatibility with
	// single-item AckLease test hooks at low concurrency.
	if len(batch) == 1 {
		e := batch[0]
		e.resCh <- b.client.AckLease(e.ctx, e.req)
		return
	}

	reqs := make([]stqueue.AckLeaseReq, len(batch))
	for i, e := range batch {
		reqs[i] = e.req
	}

	flushCtx, cancel := buildBatchContext(batch)
	defer cancel()

	resp, err := b.client.AckLeaseBatch(flushCtx, stqueue.AckLeaseBatchReq{
		Items: reqs,
	})
	// Deliver per-item results whenever the backend populated a full Results
	// slice (including partial multi-shard failures where healthy shards
	// committed and returned nil while a failing shard returned an error).
	if len(resp.Results) == len(batch) {
		for i, e := range batch {
			e.resCh <- resp.Results[i].Err
		}
		return
	}
	if err != nil {
		for _, e := range batch {
			e.resCh <- err
		}
		return
	}
	mismatchErr := fmt.Errorf("ssqueue: ack lease batch result length mismatch: got %d, want %d", len(resp.Results), len(batch))
	for _, e := range batch {
		e.resCh <- mismatchErr
	}
}

// buildBatchContext detaches cancellation from individual callers so one
// canceled caller cannot abort sibling completions in the same AckLeaseBatch
// RPC, while keeping the latest deadline (or no deadline if any caller has
// none).
func buildBatchContext(batch []*ackEntry) (context.Context, context.CancelFunc) {
	base := context.WithoutCancel(batch[0].ctx)
	var latest time.Time
	for _, e := range batch {
		dl, ok := e.ctx.Deadline()
		if !ok {
			return base, func() {}
		}
		if latest.IsZero() || dl.After(latest) {
			latest = dl
		}
	}
	return context.WithDeadline(base, latest)
}
