package executor

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// scriptedQueue returns errs[n] for the nth Enqueue call and nil once errs
// runs out, recording what each call was given.
type scriptedQueue struct {
	queue.Queue
	mu   sync.Mutex
	errs []error
	// afterCall, if set, runs at the end of the nth (0-indexed) Enqueue call.
	afterCall func(n int)

	jobIDs       []string
	ctxErrs      []error
	hasDeadlines []bool
}

func (q *scriptedQueue) Enqueue(ctx context.Context, item queue.Item, _ time.Time, _ queue.EnqueueOpts) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	n := len(q.jobIDs)
	q.jobIDs = append(q.jobIDs, *item.JobID)
	q.ctxErrs = append(q.ctxErrs, ctx.Err())
	_, hasDeadline := ctx.Deadline()
	q.hasDeadlines = append(q.hasDeadlines, hasDeadline)

	if q.afterCall != nil {
		q.afterCall(n)
	}

	if n < len(q.errs) {
		return q.errs[n]
	}
	return nil
}

func (q *scriptedQueue) calls() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.jobIDs)
}

// countingTracerProvider counts the droppable spans created through it.
type countingTracerProvider struct {
	tracing.TracerProvider
	mu        sync.Mutex
	droppable int
}

func (p *countingTracerProvider) CreateDroppableSpan(ctx context.Context, name string, opts *tracing.CreateSpanOptions) (*tracing.DroppableSpan, error) {
	p.mu.Lock()
	p.droppable++
	p.mu.Unlock()
	return p.TracerProvider.CreateDroppableSpan(ctx, name, opts)
}

type stepScheduledSyncLifecycle struct {
	execution.NoopSyncLifecycleListener
	calls int
}

func (l *stepScheduledSyncLifecycle) OnStepScheduled(context.Context, sv2.Metadata, queue.Item, *string, time.Time) {
	l.calls++
}

// newAutoAdvancingClock returns a fake clock which is advanced past any
// sleeper as soon as it starts waiting, so backoffs never take real time.
func newAutoAdvancingClock(t *testing.T) *clockwork.FakeClock {
	t.Helper()

	clock := clockwork.NewFakeClock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for clock.BlockUntilContext(ctx, 1) == nil {
			clock.Advance(time.Minute)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	return clock
}

func TestDiscoveryEnqueueRetriesInPlace(t *testing.T) {
	errTransient := errors.New("transient enqueue failure")
	maxCalls := len(discoveryEnqueueBackoffs) + 1

	always := func(err error) []error {
		// More failures than there are attempts, to prove the cap.
		errs := make([]error, maxCalls+3)
		for n := range errs {
			errs[n] = err
		}
		return errs
	}

	sites := []struct {
		name string
		call func(ctx context.Context, e *executor, rc execution.RunContext) error
	}{
		{
			name: "maybeEnqueueDiscoveryStep",
			call: func(ctx context.Context, e *executor, rc execution.RunContext) error {
				return e.handleGeneratorStep(
					ctx, rc,
					state.GeneratorOpcode{Op: enums.OpcodeStepRun, ID: "step", Data: json.RawMessage(`null`)},
					queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}},
				)
			},
		},
		{
			name: "handleStepFailed",
			call: func(ctx context.Context, e *executor, rc execution.RunContext) error {
				return e.handleStepFailed(
					ctx, rc,
					state.GeneratorOpcode{
						Op:    enums.OpcodeStepFailed,
						ID:    "step",
						Error: &state.UserError{Name: "Error", Message: "boom"},
					},
					queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}},
				)
			},
		},
	}

	tests := []struct {
		name string
		errs []error
		// cancelCtx cancels the handler's context before it runs.
		cancelCtx bool
		// cancelAfterCalls cancels the handler's context once this many
		// enqueue attempts have been made (0 means never).
		cancelAfterCalls int
		wantCalls        int
		// wantErr is the enqueue error the always-retry error must wrap.
		wantErr       error
		wantScheduled int
	}{
		{
			name:          "succeeds first try",
			wantCalls:     1,
			wantScheduled: 1,
		},
		{
			name:          "already exists first try",
			errs:          []error{queue.ErrQueueItemExists},
			wantCalls:     1,
			wantScheduled: 0,
		},
		{
			name:          "fails once then succeeds",
			errs:          []error{errTransient},
			wantCalls:     2,
			wantScheduled: 1,
		},
		{
			name:          "fails until the last attempt then succeeds",
			errs:          always(errTransient)[:maxCalls-1],
			wantCalls:     maxCalls,
			wantScheduled: 1,
		},
		{
			name:          "fails then already exists on retry",
			errs:          []error{errTransient, queue.ErrQueueItemExists},
			wantCalls:     2,
			wantScheduled: 0,
		},
		{
			name:          "canceled context is not retried",
			errs:          []error{context.Canceled},
			cancelCtx:     true,
			wantCalls:     1,
			wantErr:       context.Canceled,
			wantScheduled: 0,
		},
		{
			name:             "context canceled during the first attempt stops before the backoff",
			errs:             always(errTransient),
			cancelAfterCalls: 1,
			wantCalls:        1,
			wantErr:          errTransient,
			wantScheduled:    0,
		},
		{
			name:             "context canceled during a retry stops the remaining retries",
			errs:             always(errTransient),
			cancelAfterCalls: 2,
			wantCalls:        2,
			wantErr:          errTransient,
			wantScheduled:    0,
		},
		{
			name:          "fails every time",
			errs:          always(errTransient),
			wantCalls:     maxCalls,
			wantErr:       errTransient,
			wantScheduled: 0,
		},
	}

	for _, site := range sites {
		for _, tc := range tests {
			t.Run(site.name+"/"+tc.name, func(t *testing.T) {
				q := &scriptedQueue{errs: tc.errs}
				tp := &countingTracerProvider{TracerProvider: tracing.NewNoopTracerProvider()}
				sl := &stepScheduledSyncLifecycle{}
				e := &executor{
					smv2:           &stubRunService{},
					queue:          q,
					log:            logger.From(context.Background()),
					tracerProvider: tp,
					clock:          newAutoAdvancingClock(t),
					syncLifecycles: []execution.SyncLifecycleListener{sl},
				}
				rc := &mockRunContext{
					md: sv2.Metadata{
						ID:     sv2.ID{RunID: ulid.MustNew(ulid.Now(), nil), FunctionID: uuid.New()},
						Config: *sv2.InitConfig(&sv2.Config{}),
					},
				}

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.cancelCtx {
					cancel()
				}
				if tc.cancelAfterCalls > 0 {
					q.afterCall = func(n int) {
						if n+1 == tc.cancelAfterCalls {
							cancel()
						}
					}
				}

				err := site.call(ctx, e, rc)

				require.Equal(t, tc.wantCalls, q.calls())
				if tc.wantErr != nil {
					require.Error(t, err)
					require.ErrorIs(t, err, tc.wantErr)
					require.True(t, queue.IsAlwaysRetryable(err))
				} else {
					require.NoError(t, err)
				}

				// Every attempt enqueues the same job, so retries dedupe.
				for _, jobID := range q.jobIDs {
					require.Equal(t, q.jobIDs[0], jobID)
				}

				// The first attempt runs on the handler's context.  Retries
				// run on it too, w/ their own deadline, and never start once
				// it is done.
				require.False(t, q.hasDeadlines[0])
				if tc.cancelCtx {
					require.ErrorIs(t, q.ctxErrs[0], context.Canceled)
				}
				for n := 1; n < len(q.ctxErrs); n++ {
					require.NoError(t, q.ctxErrs[n], "retry %d ran on a done context", n)
					require.True(t, q.hasDeadlines[n], "retry %d had no deadline", n)
				}

				// Everything around the enqueue happens once, however many
				// attempts the enqueue took.
				require.Equal(t, 1, tp.droppable)
				require.Equal(t, tc.wantScheduled, sl.calls)
			})
		}
	}
}
