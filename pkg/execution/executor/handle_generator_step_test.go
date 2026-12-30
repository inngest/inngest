package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type stubRunService struct {
	sv2.RunService
	saveStepErr error
}

func (s *stubRunService) SaveStep(_ context.Context, _ sv2.ID, _ string, _ []byte) (bool, error) {
	return false, s.saveStepErr
}

type stubQueue struct {
	queue.Queue
	enqueued []queue.Item
}

func (q *stubQueue) Enqueue(_ context.Context, item queue.Item, _ time.Time, _ queue.EnqueueOpts) error {
	q.enqueued = append(q.enqueued, item)
	return nil
}

// dedupeQueue mimics queue-level dedup: the first enqueue for a given JobID
// succeeds; subsequent calls for the same ID return ErrQueueItemExists.
type dedupeQueue struct {
	queue.Queue
	mu       sync.Mutex
	enqueued []queue.Item
}

func (q *dedupeQueue) Enqueue(_ context.Context, item queue.Item, _ time.Time, _ queue.EnqueueOpts) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.enqueued {
		if e.JobID != nil && item.JobID != nil && *e.JobID == *item.JobID {
			return queue.ErrQueueItemExists
		}
	}
	q.enqueued = append(q.enqueued, item)
	return nil
}

func TestMaybeEnqueueDiscoveryStepCoalesces(t *testing.T) {
	runID := ulid.MustNew(ulid.Now(), nil)
	ck := computeParallelCoalesceKey(runID.String(), []string{"step-a", "step-b"})

	q := &dedupeQueue{}
	e := &executor{
		queue:          q,
		log:            logger.From(context.Background()),
		tracerProvider: tracing.NewNoopTracerProvider(),
	}

	rc := &mockRunContext{
		md: sv2.Metadata{
			ID:     sv2.ID{RunID: runID, FunctionID: uuid.New()},
			Config: *sv2.InitConfig(&sv2.Config{}),
		},
		lifecycleItem: queue.Item{ParallelCoalesceKey: &ck},
	}

	gen := state.GeneratorOpcode{Op: enums.OpcodeStepRun, ID: "step-a"}
	edge := queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}}

	for i := 0; i < 3; i++ {
		err := e.maybeEnqueueDiscoveryStep(context.Background(), rc, gen, edge, uuid.New().String(), false, rc.LifecycleItem().ParallelCoalesceKey)
		require.NoError(t, err)
	}

	require.Len(t, q.enqueued, 1, "all parallel completions must coalesce to a single discovery enqueue")
	require.Equal(t, fmt.Sprintf("%s-%s-discover", runID, ck), *q.enqueued[0].JobID)
}

// A non-atomic SaveStep lets all N concurrent completions see hasPendingSteps=false.
// The coalesce key must still reduce them to one discovery enqueue.
func TestHandleGeneratorStep_ConcurrentCompletionsCoalesce(t *testing.T) {
	runID := ulid.MustNew(ulid.Now(), nil)
	ck := computeParallelCoalesceKey(runID.String(), []string{"step-a", "step-b"})

	q := &dedupeQueue{}
	e := &executor{
		smv2:           &stubRunService{}, // always returns hasPendingSteps=false
		queue:          q,
		log:            logger.From(context.Background()),
		tracerProvider: tracing.NewNoopTracerProvider(),
	}

	rc := &mockRunContext{
		md: sv2.Metadata{
			ID:     sv2.ID{RunID: runID, FunctionID: uuid.New()},
			Config: *sv2.InitConfig(&sv2.Config{}),
		},
		lifecycleItem: queue.Item{ParallelCoalesceKey: &ck},
	}

	edge := queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}}
	for _, stepID := range []string{"step-a", "step-b"} {
		err := e.handleGeneratorStep(
			context.Background(), rc,
			state.GeneratorOpcode{Op: enums.OpcodeStepRun, ID: stepID, Data: json.RawMessage(`null`)},
			edge,
		)
		require.NoError(t, err)
	}

	require.Len(t, q.enqueued, 1)
	require.Equal(t, fmt.Sprintf("%s-%s-discover", runID, ck), *q.enqueued[0].JobID)
}

func TestHandleGeneratorStepPlanned_StampsCoalesceKey(t *testing.T) {
	runID := ulid.MustNew(ulid.Now(), nil)
	stepIDs := []string{"step-a", "step-b", "step-c"}
	ck := computeParallelCoalesceKey(runID.String(), stepIDs)

	q := &stubQueue{}
	e := &executor{
		queue:          q,
		log:            logger.From(context.Background()),
		tracerProvider: tracing.NewNoopTracerProvider(),
	}

	rc := &mockRunContext{md: sv2.Metadata{
		ID:     sv2.ID{RunID: runID, FunctionID: uuid.New()},
		Config: *sv2.InitConfig(&sv2.Config{}),
	}}

	group := OpcodeGroup{ParallelCoalesceKey: ck}
	edge := queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}}

	for _, id := range stepIDs {
		err := e.handleGeneratorStepPlanned(
			context.Background(), rc,
			state.GeneratorOpcode{Op: enums.OpcodeStepPlanned, ID: id},
			edge, group,
		)
		require.NoError(t, err)
	}

	require.Len(t, q.enqueued, len(stepIDs))
	for _, item := range q.enqueued {
		require.NotNil(t, item.ParallelCoalesceKey)
		require.Equal(t, ck, *item.ParallelCoalesceKey)
	}
}

// Planned steps call the SDK, so each planned step's queue item must carry the
// run's auto-release semaphores (eg. connect worker concurrency) like every
// other step item.  Manual-release semaphores stay on the start job only.
func TestHandleGeneratorStepPlanned_AddsStepSemaphores(t *testing.T) {
	appSem := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDApp(uuid.New()),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseAuto,
	}
	fnSem := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDFn(uuid.New()),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseManual,
	}

	q := &stubQueue{}
	e := &executor{
		queue:          q,
		log:            logger.From(context.Background()),
		tracerProvider: tracing.NewNoopTracerProvider(),
	}

	rc := &mockRunContext{md: sv2.Metadata{
		ID: sv2.ID{RunID: ulid.MustNew(ulid.Now(), nil), FunctionID: uuid.New()},
		Config: *sv2.InitConfig(&sv2.Config{
			Semaphores: []constraintapi.Semaphore{appSem, fnSem},
		}),
	}}

	edge := queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}}
	for _, id := range []string{"step-a", "step-b"} {
		err := e.handleGeneratorStepPlanned(
			context.Background(), rc,
			state.GeneratorOpcode{Op: enums.OpcodeStepPlanned, ID: id},
			edge, OpcodeGroup{},
		)
		require.NoError(t, err)
	}

	require.Len(t, q.enqueued, 2)
	for _, item := range q.enqueued {
		require.Equal(t, []constraintapi.Semaphore{appSem}, item.Semaphores)
	}
}

// EXE-1625: when the SDK responds with a step that the checkpoint path
// already saved with different bytes, SaveStep returns ErrDuplicateResponse.
// The executor must still enqueue the next discovery edge or the run
// strands with no in-flight queue items.
func TestHandleGeneratorStepEnqueuesDiscoveryOnDuplicate(t *testing.T) {
	q := &stubQueue{}
	e := &executor{
		smv2:           &stubRunService{saveStepErr: state.ErrDuplicateResponse},
		queue:          q,
		log:            logger.From(context.Background()),
		tracerProvider: tracing.NewNoopTracerProvider(),
	}

	rc := &mockRunContext{md: sv2.Metadata{
		ID:     sv2.ID{RunID: ulid.MustNew(ulid.Now(), nil), FunctionID: uuid.New()},
		Config: *sv2.InitConfig(&sv2.Config{}),
	}}

	err := e.handleGeneratorStep(
		context.Background(),
		rc,
		state.GeneratorOpcode{Op: enums.OpcodeStepRun, ID: "step", Data: json.RawMessage(`null`)},
		queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}},
	)
	require.NoError(t, err)
	require.Len(t, q.enqueued, 1, "expected discovery enqueue despite duplicate save")
}

type erroringQueue struct {
	queue.Queue
	err error
}

func (q *erroringQueue) Enqueue(_ context.Context, _ queue.Item, _ time.Time, _ queue.EnqueueOpts) error {
	return q.err
}

// A failed discovery enqueue (eg. a canceled context while queue-proxy selects
// a shard) must always be retried, even when the SDK asked for no retries (eg.
// the Go SDK sets NoRetry for every OpcodeStepFailed).  Otherwise functions w/
// retries: 0 permanently fail the edge job and the run strands as Running w/ no
// queue items.
func TestDiscoveryEnqueueFailureAlwaysRetries(t *testing.T) {
	stepErr := state.UserError{Name: "Error", Message: "boom"}
	retryAt := time.Now().Add(time.Minute)

	tests := []struct {
		name string
		resp state.DriverResponse
	}{
		{
			name: "step run",
			resp: state.DriverResponse{
				StatusCode: 206,
				Generator:  []*state.GeneratorOpcode{{Op: enums.OpcodeStepRun, ID: "step", Data: json.RawMessage(`null`)}},
			},
		},
		{
			name: "step run w/ retry at",
			resp: state.DriverResponse{
				StatusCode: 206,
				RetryAt:    &retryAt,
				Generator:  []*state.GeneratorOpcode{{Op: enums.OpcodeStepRun, ID: "step", Data: json.RawMessage(`null`)}},
			},
		},
		{
			name: "step failed w/ no retry",
			resp: state.DriverResponse{
				StatusCode: 206,
				NoRetry:    true,
				Generator:  []*state.GeneratorOpcode{{Op: enums.OpcodeStepFailed, ID: "step", Error: &stepErr}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := &executor{
				smv2:           &stubRunService{},
				queue:          &erroringQueue{err: context.Canceled},
				log:            logger.From(context.Background()),
				tracerProvider: tracing.NewNoopTracerProvider(),
				clock:          newAutoAdvancingClock(t),
			}
			i := &runInstance{
				md: sv2.Metadata{
					ID:     sv2.ID{RunID: ulid.MustNew(ulid.Now(), nil), FunctionID: uuid.New()},
					Config: *sv2.InitConfig(&sv2.Config{}),
				},
				edge: inngest.Edge{Incoming: "step"},
				item: queue.Item{Payload: queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}}},
			}
			resp := tc.resp

			err := e.HandleGeneratorResponse(context.Background(), i, &resp)
			require.Error(t, err)
			require.ErrorContains(t, err, context.Canceled.Error())

			// Wrapped the same way the executor wraps it, on the first and only
			// attempt of a function w/ no retries.
			wrapped := fmt.Errorf("error handling generator response: %w", err)
			require.True(t, queue.IsAlwaysRetryable(wrapped))
			require.True(t, queue.ShouldRetry(wrapped, 0, 1))
		})
	}
}
