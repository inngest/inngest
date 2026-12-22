package listener

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
)

// disabledState tracks a backend's terminal disabled state across every entity
// batcher so the warning is logged once for the whole dual-write path, not once
// per table per flush.
type disabledState struct {
	backend string
	flag    atomic.Bool
	once    sync.Once
}

func (d *disabledState) disable(ctx context.Context, err error) {
	d.flag.Store(true)
	d.once.Do(func() {
		backend := d.backend
		if backend == "" {
			backend = "tracing"
		}
		logger.StdlibLogger(ctx).Warn(
			"dualwrite: "+backend+" dual-write permanently disabled for this process's lifetime; no further rows will be staged",
			"backend", backend,
			"error", err,
		)
	})
}

func (d *disabledState) disabled() bool { return d.flag.Load() }

type batcherOpts struct {
	maxSize       int
	flushInterval time.Duration
	// disabled is shared across every table's batcher (NewBatchingSink passes
	// one instance to all of them); left nil, each batcher gets its own.
	disabled *disabledState
	// classifier classifies backend-specific retryable and terminal-disabled
	// flush errors. When nil, errors are neither retried nor treated as
	// permanently disabling the backend.
	classifier tracingv3.FlushErrorClassifier

	// Retry bounds (see flushWithRetry); zero means the package default.
	maxAttempts      int
	retryBaseDelay   time.Duration
	retryMaxDelay    time.Duration
	finalFlushBudget time.Duration
}

// batcher drains a single per-entity channel, buffering items until maxSize
// or flushInterval, then hands them to flush (an Inserter method). A flush
// that fails with a retryable error (per opts.classifier) is retried with
// bounded backoff; any other failure (or running out of attempts) is logged
// and the batch is dropped -- it is never surfaced to the channel's senders.
// A terminal disabled error stops the batcher for good instead of being
// re-logged on every flush.
type batcher[T any] struct {
	// name identifies the entity in logs (e.g. "events").
	name     string
	flush    func(ctx context.Context, items []T) error
	in       chan T
	opts     batcherOpts
	stopc    chan struct{}
	stopOnce sync.Once
}

func newBatcher[T any](name string, in chan T, flush func(ctx context.Context, items []T) error, opts batcherOpts) *batcher[T] {
	if opts.maxSize <= 0 {
		opts.maxSize = 10_000
	}
	if opts.flushInterval <= 0 {
		opts.flushInterval = 200 * time.Millisecond
	}
	if opts.maxAttempts <= 0 {
		opts.maxAttempts = flushMaxAttempts
	}
	if opts.retryBaseDelay <= 0 {
		opts.retryBaseDelay = flushRetryBaseDelay
	}
	if opts.retryMaxDelay <= 0 {
		opts.retryMaxDelay = flushRetryMaxDelay
	}
	if opts.finalFlushBudget <= 0 {
		opts.finalFlushBudget = finalFlushBudget
	}
	if opts.disabled == nil {
		opts.disabled = &disabledState{}
	}
	return &batcher[T]{name: name, flush: flush, in: in, opts: opts, stopc: make(chan struct{})}
}

func (b *batcher[T]) stop() { b.stopOnce.Do(func() { close(b.stopc) }) }

func (b *batcher[T]) isRetryable(err error) bool {
	if err == nil || b.opts.classifier == nil || b.isDisabled(err) {
		return false
	}
	return b.opts.classifier.IsRetryableFlushError(err)
}

func (b *batcher[T]) isDisabled(err error) bool {
	if err == nil || b.opts.classifier == nil {
		return false
	}
	return b.opts.classifier.IsDisabledFlushError(err)
}

// flushExecTimeout bounds a single flush's Inserter call regardless of run's
// own ctx (which NewBatchingSink starts with context.Background() and never
// expires on its own).
const flushExecTimeout = 30 * time.Second

// Retry bounds for flushWithRetry. 5 attempts with 100ms -> 800ms backoff is
// ~1.5s of sleeping at most, so a transient conflict/overload storm stalls one
// batcher briefly (while its channel keeps buffering) rather than forever.
const (
	flushMaxAttempts    = 5
	flushRetryBaseDelay = 100 * time.Millisecond
	flushRetryMaxDelay  = 2 * time.Second
)

// finalFlushBudget bounds the shutdown flush (attempts + backoff together),
// so Close never waits on retries for longer than this.
const finalFlushBudget = 10 * time.Second

// flushWithRetry runs flush (rows is just for logs), retrying retryable
// failures up to maxAttempts times with exponential backoff (after a
// tracingv3.PartialFlushError, only its Retry runs). base bounds every attempt
// and the backoff between them (the final flush's budget). interrupted is true
// when a non-final flush gave up mid-backoff because stopc closed (or ctx
// ended), in which case rest is what's still left to run and the caller keeps
// it for the final flush.
func (b *batcher[T]) flushWithRetry(ctx, base context.Context, flush func(context.Context) error, rows int, final bool, stopc <-chan struct{}) (interrupted bool, rest func(context.Context) error, err error) {
	var done <-chan struct{}
	if !final {
		done = ctx.Done()
	}

	rest = flush
	delay := b.opts.retryBaseDelay
	for attempt := 1; ; attempt++ {
		flushCtx, cancel := context.WithTimeout(base, flushExecTimeout)
		err = rest(flushCtx)
		cancel()
		if p := (*tracingv3.PartialFlushError)(nil); errors.As(err, &p) && p.Retry != nil {
			rest = p.Retry
		}
		if err == nil || !b.isRetryable(err) || attempt >= b.opts.maxAttempts || base.Err() != nil {
			return false, nil, err
		}

		logger.StdlibLogger(ctx).Debug("dualwrite: retrying batch after transient flush failure",
			"entity", b.name, "attempt", attempt, "error", err, "rows", rows)
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-stopc:
			t.Stop()
			return true, rest, err
		case <-done:
			t.Stop()
			return true, rest, err
		case <-base.Done():
			t.Stop()
			return false, nil, err
		}
		delay = min(delay*2, b.opts.retryMaxDelay)
	}
}

func (b *batcher[T]) run(ctx context.Context) {
	buf := make([]T, 0, b.opts.maxSize)
	timer := time.NewTimer(b.opts.flushInterval)
	defer timer.Stop()

	// flushBuf flushes buf with retries (see flushWithRetry). final is the
	// shutdown flush: it gets a bounded budget and can't be interrupted by
	// stop. A non-final flush whose retry backoff is interrupted by stop
	// keeps what's left of it (resume, covering buf[:resumeN]) for the final
	// flush instead of dropping it.
	var (
		resume  func(context.Context) error
		resumeN int
	)
	flushBuf := func(final bool) {
		if len(buf) == 0 {
			return
		}
		if b.opts.disabled.disabled() {
			buf, resume = buf[:0], nil
			return
		}
		logger.StdlibLogger(ctx).Debug("dualwrite: flushing batch", "entity", b.name, "rows", len(buf))
		base := context.WithoutCancel(ctx)
		stopc := b.stopc
		if final {
			var cancel context.CancelFunc
			base, cancel = context.WithTimeout(base, b.opts.finalFlushBudget)
			defer cancel()
			stopc = nil
		}

		items := buf
		var err error
		if resume != nil {
			// Usually the final flush, but a non-final one can get here too
			// if run took another item off b.in (and hit maxSize) before
			// seeing stopc. If that's interrupted again, keep what's left of
			// it (and buf) for the final flush, same as the items path below.
			interrupted, rest, resumeErr := b.flushWithRetry(ctx, base, resume, resumeN, final, stopc)
			if interrupted {
				resume = rest
				return
			}
			items, resume, err = buf[resumeN:], nil, resumeErr
		}
		if len(items) > 0 {
			interrupted, rest, itemsErr := b.flushWithRetry(ctx, base, func(ctx context.Context) error { return b.flush(ctx, items) }, len(items), final, stopc)
			if interrupted {
				resume, resumeN = rest, len(buf)
				return
			}
			err = errors.Join(err, itemsErr)
		}
		if err != nil {
			if b.isDisabled(err) {
				b.opts.disabled.disable(ctx, err)
			} else {
				logger.StdlibLogger(ctx).Warn("dualwrite: dropping batch after flush failure", "entity", b.name, "error", err, "rows", len(buf))
			}
		}
		buf = buf[:0]
	}

	// drainRemaining does one final non-blocking sweep of b.in before the
	// last flush on exit, so a row already sitting in the channel when
	// stop()/ctx cancellation fires isn't lost to select's pseudo-random
	// tie-break. It must stay non-blocking: senders never close b.in, so a
	// drain-until-empty could run forever if a hook is still sending.
	drainRemaining := func() {
		for {
			select {
			case item := <-b.in:
				buf = append(buf, item)
			default:
				return
			}
		}
	}

	for {
		// Terminal state: stop draining and flushing entirely rather than
		// building INSERTs for a backend that is permanently unavailable. The
		// listener's hooks keep working untouched -- their channels simply
		// fill up and each send takes the drop-and-count path instead.
		if b.opts.disabled.disabled() {
			return
		}

		select {
		case item := <-b.in:
			buf = append(buf, item)
			if len(buf) >= b.opts.maxSize {
				flushBuf(false)
				timer.Reset(b.opts.flushInterval)
			}
		case <-timer.C:
			flushBuf(false)
			timer.Reset(b.opts.flushInterval)
		case <-b.stopc:
			drainRemaining()
			flushBuf(true)
			return
		case <-ctx.Done():
			drainRemaining()
			flushBuf(true)
			return
		}
	}
}
