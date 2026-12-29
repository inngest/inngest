package executor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestCancelledRunCacheBounded(t *testing.T) {
	e := &executor{}
	require.NoError(t, WithCancelledRunCleanup()(e))
	cache := e.cancelledRuns
	ids := make([]sv2.ID, cancelledRunCacheLimit+1)
	for i := range ids {
		id := sv2.ID{RunID: ulid.Make()}
		ids[i] = id
		if i == cancelledRunCacheLimit {
			// A duplicate must not move the oldest entry to the end.
			cache.add(ids[0])
		}
		cache.add(id)
	}

	require.False(t, cache.contains(ids[0]))
	require.True(t, cache.contains(ids[1]))
	require.True(t, cache.contains(ids[cancelledRunCacheLimit]))
	cache.add(ids[1])
	require.Len(t, cache.keys, cancelledRunCacheLimit)
	require.Len(t, cache.fifo, cancelledRunCacheLimit)
}

func TestCancelledRunCacheConcurrent(t *testing.T) {
	e := &executor{}
	require.NoError(t, WithCancelledRunCleanup()(e))
	cache := e.cancelledRuns
	first := sv2.ID{RunID: ulid.Make()}
	cache.add(first)

	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range cancelledRunCacheLimit / 4 {
				cache.add(sv2.ID{RunID: ulid.Make()})
				cache.contains(first)
			}
		})
	}
	workers.Wait()
	require.False(t, cache.contains(first))
	require.Len(t, cache.keys, cancelledRunCacheLimit)
	require.Len(t, cache.fifo, cancelledRunCacheLimit)
}

type cancelledRunTraceReader struct {
	cqrs.TraceReader
	run *cqrs.TraceRun
	err error
	ids []cqrs.TraceRunIdentifier
}

func (r *cancelledRunTraceReader) GetTraceRun(_ context.Context, id cqrs.TraceRunIdentifier) (*cqrs.TraceRun, error) {
	r.ids = append(r.ids, id)
	return r.run, r.err
}

func TestIsCancelledRunGone(t *testing.T) {
	ctx := context.Background()
	id := sv2.ID{
		RunID:      ulid.Make(),
		FunctionID: uuid.New(),
		Tenant:     sv2.Tenant{AccountID: uuid.New(), EnvID: uuid.New(), AppID: uuid.New()},
	}
	noApp := id
	noApp.Tenant.AppID = uuid.Nil
	otherAccount, otherEnv, otherFunction := id, id, id
	otherAccount.Tenant.AccountID = uuid.New()
	otherEnv.Tenant.EnvID = uuid.New()
	otherFunction.FunctionID = uuid.New()

	cancelled := cqrs.TraceRun{
		AccountID:   id.Tenant.AccountID,
		WorkspaceID: id.Tenant.EnvID,
		FunctionID:  id.FunctionID,
		RunID:       id.RunID.String(),
		Status:      enums.RunStatusCancelled,
	}
	completed, failed, foreign := cancelled, cancelled, cancelled
	completed.Status = enums.RunStatusCompleted
	failed.Status = enums.RunStatusFailed
	foreign.WorkspaceID = otherEnv.Tenant.EnvID

	t.Run("disabled", func(t *testing.T) {
		runState := &failedRunService{mdErr: state.ErrRunNotFound}
		trace := &cancelledRunTraceReader{run: &cancelled}
		e := &executor{smv2: runState, traceReader: trace}
		require.False(t, e.IsCancelledRunGone(ctx, id))
		require.Zero(t, runState.mdCalls.Load())
		require.Empty(t, trace.ids)
	})

	t.Run("no state service", func(t *testing.T) {
		e := &executor{}
		require.NoError(t, WithCancelledRunCleanup()(e))
		e.cancelledRuns.add(id)
		require.False(t, e.IsCancelledRunGone(ctx, id))
	})

	for _, tc := range []struct {
		name   string
		id     sv2.ID
		cached bool
		mdErr  error
		reader *cancelledRunTraceReader
		want   bool
	}{
		{name: "cached cancellation", id: id, cached: true, mdErr: state.ErrRunNotFound, want: true},
		{name: "app ID omitted", id: noApp, cached: true, mdErr: state.ErrRunNotFound, want: true},
		{name: "different account", id: otherAccount, cached: true, mdErr: state.ErrRunNotFound},
		{name: "different environment", id: otherEnv, cached: true, mdErr: state.ErrRunNotFound},
		{name: "different function", id: otherFunction, cached: true, mdErr: state.ErrRunNotFound},
		{name: "persisted cancellation", id: noApp, mdErr: state.ErrRunNotFound, reader: &cancelledRunTraceReader{run: &cancelled}, want: true},
		{name: "persisted completion", id: id, mdErr: state.ErrRunNotFound, reader: &cancelledRunTraceReader{run: &completed}},
		{name: "persisted failure", id: id, mdErr: state.ErrRunNotFound, reader: &cancelledRunTraceReader{run: &failed}},
		{name: "unknown run", id: id, mdErr: state.ErrRunNotFound},
		{name: "nil trace", id: id, mdErr: state.ErrRunNotFound, reader: &cancelledRunTraceReader{}},
		{name: "trace lookup error", id: id, mdErr: state.ErrRunNotFound, reader: &cancelledRunTraceReader{err: errors.New("trace storage unavailable")}},
		{name: "trace in different workspace", id: id, mdErr: state.ErrRunNotFound, reader: &cancelledRunTraceReader{run: &foreign}},
		{name: "active metadata", id: id, cached: true},
		{name: "metadata lookup error", id: id, cached: true, mdErr: errors.New("redis unavailable")},
		{name: "metadata not found", id: id, cached: true, mdErr: sv2.ErrMetadataNotFound, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &executor{smv2: &failedRunService{mdErr: tc.mdErr}}
			require.NoError(t, WithCancelledRunCleanup()(e))
			if tc.cached {
				e.cancelledRuns.add(id)
			}
			if tc.reader != nil {
				e.traceReader = tc.reader
			}
			require.Equal(t, tc.want, e.IsCancelledRunGone(ctx, tc.id))
			if tc.reader != nil {
				require.Equal(t, []cqrs.TraceRunIdentifier{{
					AccountID:   tc.id.Tenant.AccountID,
					WorkspaceID: tc.id.Tenant.EnvID,
					FunctionID:  tc.id.FunctionID,
					RunID:       tc.id.RunID,
				}}, tc.reader.ids)
			}
		})
	}
}

type cancelledRunDeleteRecorder struct {
	*failedRunService
	cache          *cancelledRunCache
	cachedAtDelete map[sv2.ID]bool
}

func (r *cancelledRunDeleteRecorder) Delete(ctx context.Context, id sv2.ID, opts ...sv2.DeleteOption) error {
	r.cachedAtDelete[id] = r.cache.contains(id)
	return r.failedRunService.Delete(ctx, id, opts...)
}

func TestFinalizeRecordsCancelledRuns(t *testing.T) {
	ctx := context.Background()
	e := &executor{
		log:            logger.VoidLogger(),
		shards:         missingShardRegistry{},
		tracerProvider: tracing.NewOtelTracerProvider(nil, time.Millisecond),
		fl:             &failedRunFunctionLoader{slug: "app-fn"},
	}
	require.NoError(t, WithCancelledRunCleanup()(e))
	runState := &cancelledRunDeleteRecorder{
		failedRunService: &failedRunService{slug: "app-fn"},
		cache:            e.cancelledRuns,
		cachedAtDelete:   make(map[sv2.ID]bool),
	}
	e.smv2 = runState

	cancelled := sv2.ID{RunID: ulid.Make(), FunctionID: uuid.New()}
	completed := cancelled
	completed.RunID = ulid.Make()
	for _, id := range []sv2.ID{cancelled, completed} {
		md, err := runState.LoadMetadata(ctx, id)
		require.NoError(t, err)
		evts, err := runState.LoadEvents(ctx, id)
		require.NoError(t, err)
		opts := execution.FinalizeOpts{
			Metadata: md,
			Response: execution.FinalizeResponse{Type: execution.FinalizeResponseDriver},
			Optional: execution.FinalizeOptional{FnSlug: "app-fn", InputEvents: evts},
		}
		if id == cancelled {
			opts.Optional.Cancel = true
			opts.Optional.Reason = "cancel"
		}
		require.NoError(t, e.Finalize(ctx, opts))
	}

	require.Equal(t, map[sv2.ID]bool{cancelled: true, completed: false}, runState.cachedAtDelete)
	require.True(t, e.cancelledRuns.contains(cancelled))
	require.False(t, e.cancelledRuns.contains(completed))
}

type cancelledJobExecutor struct {
	failingJobExecutor
	cancelled bool
	checked   []sv2.ID
}

func (e *cancelledJobExecutor) IsCancelledRunGone(_ context.Context, id sv2.ID) bool {
	e.checked = append(e.checked, id)
	return e.cancelled
}

func (e *cancelledJobExecutor) ResumePauseTimeout(context.Context, state.Pause, execution.ResumeRequest) error {
	return e.err
}

func TestHandleQueueItemDropsCancelledRun(t *testing.T) {
	maxAttempts := 3
	for _, sentinel := range []error{state.ErrRunNotFound, state.ErrEventNotFound, sv2.ErrMetadataNotFound} {
		for _, attempt := range []int{0, 2} {
			t.Run(fmt.Sprintf("%v/attempt %d", sentinel, attempt), func(t *testing.T) {
				exec := &cancelledJobExecutor{
					failingJobExecutor: failingJobExecutor{err: fmt.Errorf("execute: %w", sentinel)},
					cancelled:          true,
				}
				s := &Service{exec: exec}
				item := queue.Item{
					Identifier: state.Identifier{
						RunID: ulid.Make(), WorkflowID: uuid.New(), AccountID: uuid.New(), WorkspaceID: uuid.New(),
					},
					Attempt:     attempt,
					MaxAttempts: &maxAttempts,
					Payload:     queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}},
				}

				continuation, err := s.handleQueueItem(context.Background(), item)
				require.NoError(t, err)
				require.False(t, continuation)
				require.Empty(t, exec.finalized)
				require.Equal(t, []sv2.ID{sv2.IDFromV1(item.Identifier)}, exec.checked)
			})
		}
	}
}

func TestHandleQueueItemPreservesMissingRunRetries(t *testing.T) {
	maxAttempts := 3
	item := queue.Item{
		MaxAttempts: &maxAttempts,
		Payload:     queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}},
	}

	for _, sentinel := range []error{state.ErrRunNotFound, state.ErrEventNotFound, sv2.ErrMetadataNotFound} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			jobErr := fmt.Errorf("execute: %w", sentinel)
			exec := &cancelledJobExecutor{failingJobExecutor: failingJobExecutor{err: jobErr}}
			s := &Service{exec: exec}

			item := item
			continuation, err := s.handleQueueItem(context.Background(), item)
			require.Same(t, jobErr, err)
			require.False(t, continuation)
			require.True(t, queue.ShouldRetry(err, item.Attempt, maxAttempts))
			require.Empty(t, exec.finalized)

			item.Attempt = maxAttempts - 1
			continuation, err = s.handleQueueItem(context.Background(), item)
			require.Same(t, jobErr, err)
			require.False(t, continuation)
			require.False(t, queue.ShouldRetry(err, item.Attempt, maxAttempts))
			require.Equal(t, []error{jobErr}, exec.finalized)
		})
	}

	t.Run("storage error", func(t *testing.T) {
		jobErr := errors.New("redis unavailable")
		exec := &cancelledJobExecutor{
			failingJobExecutor: failingJobExecutor{err: jobErr},
			cancelled:          true,
		}
		s := &Service{exec: exec}

		continuation, err := s.handleQueueItem(context.Background(), item)
		require.Same(t, jobErr, err)
		require.False(t, continuation)
		require.Empty(t, exec.checked)
	})

	t.Run("application failure", func(t *testing.T) {
		message := state.ErrRunNotFound.Error()
		exec := &cancelledJobExecutor{
			failingJobExecutor: failingJobExecutor{resp: &state.DriverResponse{Err: &message}},
			cancelled:          true,
		}
		s := &Service{exec: exec}

		continuation, err := s.handleQueueItem(context.Background(), item)
		require.ErrorContains(t, err, message)
		require.False(t, continuation)
		require.Empty(t, exec.checked)
	})
}

func TestHandlePauseTimeoutCancelledRun(t *testing.T) {
	jobID := "pause-timeout"
	item := queue.Item{
		JobID: &jobID,
		Identifier: state.Identifier{
			RunID: ulid.Make(), WorkflowID: uuid.New(), AccountID: uuid.New(), WorkspaceID: uuid.New(),
		},
		Payload: queue.PayloadPauseTimeout{},
	}
	for _, tc := range []struct {
		name      string
		cancelled bool
	}{
		{name: "cancelled run", cancelled: true},
		{name: "unknown run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobErr := fmt.Errorf("resume pause: %w", state.ErrRunNotFound)
			exec := &cancelledJobExecutor{
				failingJobExecutor: failingJobExecutor{err: jobErr},
				cancelled:          tc.cancelled,
			}
			s := &Service{exec: exec, log: logger.VoidLogger()}

			err := s.handlePauseTimeout(context.Background(), item)
			if tc.cancelled {
				require.NoError(t, err)
			} else {
				require.Same(t, jobErr, err)
			}
			require.Equal(t, []sv2.ID{sv2.IDFromV1(item.Identifier)}, exec.checked)
		})
	}
}
