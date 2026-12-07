package executor

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	telemetrytrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/inngest/inngest/pkg/tracing"
)

type captureEnqueueOptsQueue struct {
	queue.Queue
	mu       sync.Mutex
	enqueued []capturedEnqueue
	err      error
}

type capturedEnqueue struct {
	item queue.Item
	at   time.Time
	opts queue.EnqueueOpts
}

func (q *captureEnqueueOptsQueue) Enqueue(_ context.Context, item queue.Item, at time.Time, opts queue.EnqueueOpts) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.enqueued = append(q.enqueued, capturedEnqueue{item: item, at: at, opts: opts})
	return q.err
}

type inspectableShard struct {
	queue.QueueShard
	name   string
	mu     sync.Mutex
	status queue.RunFinalizationStatus
	err    error
	calls  int
	lastID ulid.ULID
}

func (s *inspectableShard) Name() string {
	if s.name == "" {
		return "inspect-shard"
	}
	return s.name
}

func (s *inspectableShard) InspectTrackedRun(_ context.Context, _ queue.Scope, runID ulid.ULID) (queue.RunFinalizationStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastID = runID
	return s.status, s.err
}

func TestScheduleSetsFinalizeOnEmptyForManualSemaphores(t *testing.T) {
	tests := []struct {
		name                string
		fnConcurrency       []inngest.FnConcurrency
		wantFinalizeOnEmpty bool
	}{
		{
			name: "fn-scoped concurrency sets FinalizeOnEmpty",
			fnConcurrency: []inngest.FnConcurrency{
				{Limit: 5, Scope: inngest.FnConcurrencyScopeFn},
			},
			wantFinalizeOnEmpty: true,
		},
		{
			name: "app-scoped auto-release semaphore does not set FinalizeOnEmpty",
			fnConcurrency: []inngest.FnConcurrency{
				{ID: "app:worker-pool", Limit: 10, Scope: inngest.FnConcurrencyScopeApp},
			},
			wantFinalizeOnEmpty: false,
		},
		{
			name: "mixed app and fn concurrency sets FinalizeOnEmpty",
			fnConcurrency: []inngest.FnConcurrency{
				{ID: "app:worker-pool", Limit: 10, Scope: inngest.FnConcurrencyScopeApp},
				{Limit: 3, Scope: inngest.FnConcurrencyScopeFn},
			},
			wantFinalizeOnEmpty: true,
		},
		{
			name:                "no semaphores does not set FinalizeOnEmpty",
			fnConcurrency:       nil,
			wantFinalizeOnEmpty: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &captureEnqueueOptsQueue{}
			e := &executor{
				log:               logger.VoidLogger(),
				queue:             q,
				smv2:              &queueRoutingRunService{},
				tracerProvider:    tracing.NewNoopTracerProvider(),
				conditionalTracer: telemetrytrace.NoopConditionalTracer(),
				clock:             clockwork.NewRealClock(),
			}

			var concurrency *inngest.ConcurrencyLimits
			if len(tc.fnConcurrency) > 0 {
				concurrency = &inngest.ConcurrencyLimits{Fn: tc.fnConcurrency}
			}
			req := execution.ScheduleRequest{
				AccountID:   uuid.New(),
				WorkspaceID: uuid.New(),
				AppID:       uuid.New(),
				Function: inngest.Function{
					ID:              uuid.New(),
					FunctionVersion: 1,
					Name:            "fn-concurrency-test",
					Slug:            "app-fn-concurrency-test",
					Concurrency:     concurrency,
				},
				Events: []event.TrackedEvent{
					event.InternalEvent{
						ID: ulid.Make(),
						Event: event.Event{
							Name:      "test/event",
							Timestamp: time.Now().UnixMilli(),
							Data:      map[string]any{},
						},
					},
				},
			}

			_, _, err := e.Schedule(context.Background(), req)
			require.NoError(t, err)
			require.Len(t, q.enqueued, 1)
			require.Equal(t, queue.KindStart, q.enqueued[0].item.Kind)
			require.Equal(t, tc.wantFinalizeOnEmpty, q.enqueued[0].opts.FinalizeOnEmpty)
		})
	}
}

func TestExecuteKindFinalize_MetadataNotFoundAcks(t *testing.T) {
	for _, sentinel := range []error{sv2.ErrMetadataNotFound, state.ErrRunNotFound} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			shard := &inspectableShard{
				status: queue.RunFinalizationStatus{NormalJobs: 1, Finalizing: true, Tracked: true},
			}
			registry, err := queue.NewSingleShardRegistry(shard)
			require.NoError(t, err)

			runState := &startedRunService{loadErr: sentinel}
			e := &executor{
				log:               logger.VoidLogger(),
				smv2:              runState,
				shards:            registry,
				tracerProvider:    tracing.NewNoopTracerProvider(),
				conditionalTracer: telemetrytrace.NoopConditionalTracer(),
				clock:             clockwork.NewRealClock(),
			}

			id := state.Identifier{
				AccountID:   uuid.New(),
				WorkspaceID: uuid.New(),
				AppID:       uuid.New(),
				WorkflowID:  uuid.New(),
				RunID:       ulid.Make(),
			}
			item := queue.Item{
				Kind:        queue.KindFinalize,
				WorkspaceID: id.WorkspaceID,
				Identifier:  id,
			}

			resp, err := e.Execute(context.Background(), id, item, inngest.Edge{})
			require.NoError(t, err)
			require.Nil(t, resp)
			require.Equal(t, 1, runState.loads)
			require.Zero(t, shard.calls, "missing metadata should ack without inspecting the queue")
		})
	}
}

func TestExecuteKindFinalize_MetadataLoadErrorRetries(t *testing.T) {
	loadErr := errors.New("state store unavailable")
	runState := &startedRunService{loadErr: loadErr}
	e := &executor{
		log:               logger.VoidLogger(),
		smv2:              runState,
		tracerProvider:    tracing.NewNoopTracerProvider(),
		conditionalTracer: telemetrytrace.NoopConditionalTracer(),
		clock:             clockwork.NewRealClock(),
	}

	id := state.Identifier{
		AccountID:   uuid.New(),
		WorkspaceID: uuid.New(),
		AppID:       uuid.New(),
		WorkflowID:  uuid.New(),
		RunID:       ulid.Make(),
	}
	item := queue.Item{
		Kind:        queue.KindFinalize,
		WorkspaceID: id.WorkspaceID,
		Identifier:  id,
	}

	_, err := e.Execute(context.Background(), id, item, inngest.Edge{})
	require.ErrorIs(t, err, loadErr)
	require.True(t, queue.ShouldRetry(err, 0, 5), "metadata load error must remain retryable")
}

func TestExecuteKindFinalize_LiveJobsAcksWithoutFinalizing(t *testing.T) {
	ctx := context.Background()
	accountID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnID := uuid.New()
	runID := ulid.Make()

	sem := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDFn(fnID),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseManual,
	}
	m, err := memory.NewManager(memory.WithShardName("test"), memory.WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	acquireManualSemaphores(t, m, accountID, envID, fnID, []constraintapi.Semaphore{sem}, 1)

	cfg := sv2.InitConfig(&sv2.Config{
		StartedAt:  time.Now(),
		Semaphores: []constraintapi.Semaphore{sem},
	})
	cfg.SetFunctionSlug("app-fn")
	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      runID,
			FunctionID: fnID,
			Tenant:     sv2.Tenant{AccountID: accountID, EnvID: envID, AppID: appID},
		},
		Config: *cfg,
	}

	runState := newSemaphoreTestRunService(md)
	shard := &inspectableShard{
		status: queue.RunFinalizationStatus{NormalJobs: 1, Finalizing: true, Tracked: true},
	}
	registry, err := queue.NewSingleShardRegistry(shard)
	require.NoError(t, err)

	finishCalled := false
	e := &executor{
		log:               logger.VoidLogger(),
		smv2:              runState,
		shards:            registry,
		semaphoreManager:  m,
		tracerProvider:    tracing.NewNoopTracerProvider(),
		conditionalTracer: telemetrytrace.NoopConditionalTracer(),
		clock:             clockwork.NewRealClock(),
		finishHandler: func(context.Context, sv2.ID, []event.Event) error {
			finishCalled = true
			return nil
		},
	}

	id := sv2.V1FromMetadata(md)
	item := queue.Item{
		Kind:        queue.KindFinalize,
		WorkspaceID: envID,
		Identifier:  id,
	}

	_, err = e.Execute(queue.WithShardID(ctx, shard.Name()), id, item, inngest.Edge{})
	require.NoError(t, err)
	require.Equal(t, 1, shard.calls)
	require.Equal(t, runID, shard.lastID)
	require.False(t, finishCalled, "must not finalize while normal jobs remain live")

	runState.mu.Lock()
	require.False(t, runState.deleted, "must not delete metadata while normal jobs remain live")
	require.True(t, runState.exists)
	runState.mu.Unlock()

	_, usage, err := m.GetCapacity(ctx, accountID, sem.ID, sem.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(1), usage, "must not release semaphore while normal jobs remain live")
}

func TestExecuteKindFinalize_InspectErrorFailsClosed(t *testing.T) {
	ctx := context.Background()
	inspectErr := errors.New("statestore rpc timeout")

	cfg := sv2.InitConfig(&sv2.Config{StartedAt: time.Now()})
	cfg.SetFunctionSlug("app-fn")
	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      ulid.Make(),
			FunctionID: uuid.New(),
			Tenant:     sv2.Tenant{AccountID: uuid.New(), EnvID: uuid.New(), AppID: uuid.New()},
		},
		Config: *cfg,
	}
	runState := newSemaphoreTestRunService(md)
	shard := &inspectableShard{err: inspectErr}
	registry, err := queue.NewSingleShardRegistry(shard)
	require.NoError(t, err)

	e := &executor{
		log:               logger.VoidLogger(),
		smv2:              runState,
		shards:            registry,
		tracerProvider:    tracing.NewNoopTracerProvider(),
		conditionalTracer: telemetrytrace.NoopConditionalTracer(),
		clock:             clockwork.NewRealClock(),
	}

	id := sv2.V1FromMetadata(md)
	item := queue.Item{Kind: queue.KindFinalize, WorkspaceID: md.ID.Tenant.EnvID, Identifier: id}

	_, err = e.Execute(ctx, id, item, inngest.Edge{})
	require.ErrorIs(t, err, inspectErr)
	runState.mu.Lock()
	require.False(t, runState.deleted, "must fail closed and keep metadata when inspect fails")
	runState.mu.Unlock()
}

func TestExecuteKindFinalize_ReleasesSemaphoresAndRetriesOnFailure(t *testing.T) {
	ctx := context.Background()
	accountID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnID := uuid.New()
	runID := ulid.Make()

	sem1 := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDFn(fnID),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseManual,
	}
	sem2 := constraintapi.Semaphore{
		ID:               constraintapi.SemaphoreIDFnKey(fnID, "event.data.customer_id"),
		EvaluatedKeyHash: "cust-42",
		Weight:           1,
		Release:          constraintapi.SemaphoreReleaseManual,
	}

	m, err := memory.NewManager(memory.WithShardName("test"), memory.WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	acquireManualSemaphores(t, m, accountID, envID, fnID, []constraintapi.Semaphore{sem1, sem2}, 1)

	releaseErr := errors.New("constraintapi unavailable")
	faultSM := &faultSemaphoreManager{
		SemaphoreManager: m,
		failByID:         map[string]error{sem2.ID: releaseErr},
	}

	cfg := sv2.InitConfig(&sv2.Config{
		StartedAt:  time.Now(),
		Semaphores: []constraintapi.Semaphore{sem1, sem2},
	})
	cfg.SetFunctionSlug("app-fn")
	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      runID,
			FunctionID: fnID,
			Tenant:     sv2.Tenant{AccountID: accountID, EnvID: envID, AppID: appID},
		},
		Config: *cfg,
	}

	runState := newSemaphoreTestRunService(md)
	shard := &inspectableShard{
		status: queue.RunFinalizationStatus{NormalJobs: 0, Finalizing: true, Tracked: true},
	}
	registry, err := queue.NewSingleShardRegistry(shard)
	require.NoError(t, err)

	var published []event.Event
	e := &executor{
		log:               logger.VoidLogger(),
		smv2:              runState,
		shards:            registry,
		semaphoreManager:  faultSM,
		tracerProvider:    tracing.NewNoopTracerProvider(),
		conditionalTracer: telemetrytrace.NoopConditionalTracer(),
		clock:             clockwork.NewRealClock(),
		finishHandler: func(_ context.Context, _ sv2.ID, evts []event.Event) error {
			published = append(published, evts...)
			return nil
		},
	}

	id := sv2.V1FromMetadata(md)
	item := queue.Item{Kind: queue.KindFinalize, WorkspaceID: envID, Identifier: id}

	// Attempt 1: sem2 fails -> must return errSemaphoreRelease and preserve metadata.
	_, err = e.Execute(ctx, id, item, inngest.Edge{})
	require.ErrorIs(t, err, errSemaphoreRelease)
	require.ErrorContains(t, err, releaseErr.Error())
	require.Empty(t, published, "must not publish finish events before semaphore release succeeds")

	runState.mu.Lock()
	require.False(t, runState.deleted, "metadata must stay intact when semaphore release fails")
	require.True(t, runState.exists)
	runState.mu.Unlock()

	// Attempt 2: sem2 recovers -> sem1 release is idempotent, sem2 releases, metadata deleted.
	faultSM.mu.Lock()
	delete(faultSM.failByID, sem2.ID)
	faultSM.mu.Unlock()

	_, err = e.Execute(ctx, id, item, inngest.Edge{})
	require.NoError(t, err)

	for _, s := range []constraintapi.Semaphore{sem1, sem2} {
		_, usage, capErr := m.GetCapacity(ctx, accountID, s.ID, s.EvaluatedKeyHash)
		require.NoError(t, capErr)
		require.Equal(t, int64(0), usage, "semaphore %s must be released once", s.ID)
	}

	runState.mu.Lock()
	require.True(t, runState.deleted, "metadata must be deleted after semaphore releases succeed")
	require.False(t, runState.exists)
	runState.mu.Unlock()
	require.NotEmpty(t, published)
}

type recordFinishedLifecycle struct {
	execution.NoopLifecyceListener
	ch chan state.DriverResponse
}

func (l *recordFinishedLifecycle) OnFunctionFinished(_ context.Context, _ sv2.Metadata, _ queue.Item, _ []json.RawMessage, resp state.DriverResponse) {
	l.ch <- resp
}

func TestExecuteKindFinalize_LostRunWithoutTerminalResult(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clk := clockwork.NewFakeClockAt(now)

	accountID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnID := uuid.New()
	runID := ulid.Make()

	sem := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDFn(fnID),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseManual,
	}
	m, err := memory.NewManager(memory.WithShardName("test"), memory.WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })
	acquireManualSemaphores(t, m, accountID, envID, fnID, []constraintapi.Semaphore{sem}, 1)

	cfg := sv2.InitConfig(&sv2.Config{
		StartedAt:  now.Add(-25 * time.Minute),
		Semaphores: []constraintapi.Semaphore{sem},
	})
	cfg.SetFunctionSlug("app-lost-fn")
	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      runID,
			FunctionID: fnID,
			Tenant:     sv2.Tenant{AccountID: accountID, EnvID: envID, AppID: appID},
		},
		Config: *cfg,
	}

	runState := newSemaphoreTestRunService(md)
	shard := &inspectableShard{
		status: queue.RunFinalizationStatus{NormalJobs: 0, Finalizing: true, Tracked: true},
	}
	registry, err := queue.NewSingleShardRegistry(shard)
	require.NoError(t, err)

	lifecycle := &recordFinishedLifecycle{ch: make(chan state.DriverResponse, 1)}
	var published []event.Event
	e := &executor{
		log:               logger.VoidLogger(),
		smv2:              runState,
		shards:            registry,
		semaphoreManager:  m,
		tracerProvider:    tracing.NewNoopTracerProvider(),
		conditionalTracer: telemetrytrace.NoopConditionalTracer(),
		clock:             clk,
		lifecycles:        []execution.LifecycleListener{lifecycle},
		finishHandler: func(_ context.Context, _ sv2.ID, evts []event.Event) error {
			published = append(published, evts...)
			return nil
		},
	}

	id := sv2.V1FromMetadata(md)
	item := queue.Item{
		Kind:        queue.KindFinalize,
		WorkspaceID: envID,
		Identifier:  id,
		// Enqueued > 15m ago to also exercise the age alert path cleanly.
		EnqueuedAt: now.Add(-20 * time.Minute),
	}

	_, err = e.Execute(ctx, id, item, inngest.Edge{})
	require.NoError(t, err)

	_, usage, err := m.GetCapacity(ctx, accountID, sem.ID, sem.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(0), usage, "lost run semaphore must be released")

	runState.mu.Lock()
	require.True(t, runState.deleted, "lost run metadata must be deleted")
	runState.mu.Unlock()

	var names []string
	for _, evt := range published {
		names = append(names, evt.Name)
	}
	require.Contains(t, names, event.FnFinishedName)
	require.Contains(t, names, event.FnFailedName)

	select {
	case resp := <-lifecycle.ch:
		require.NotNil(t, resp.Err)
		require.True(t, resp.NoRetry)
	case <-time.After(time.Second):
		t.Fatal("expected OnFunctionFinished lifecycle hook for lost run")
	}
}

type orderedQueueOps struct {
	queue.Queue
	mu         sync.Mutex
	ops        []string
	enqueueErr error
}

func (q *orderedQueueOps) Enqueue(_ context.Context, item queue.Item, _ time.Time, _ queue.EnqueueOpts) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ops = append(q.ops, "enqueue:"+item.Kind)
	return q.enqueueErr
}

func (q *orderedQueueOps) Dequeue(_ context.Context, _ string, item queue.QueueItem, _ ...queue.DequeueOptionFn) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ops = append(q.ops, "dequeue:"+item.Data.Kind)
	return nil
}

func TestExecuteKindFinalize_OrderingContractPaths(t *testing.T) {
	t.Run("Resume enqueues successor KindEdge strictly before dequeueing KindPause timeout", func(t *testing.T) {
		ctx := context.Background()
		accountID := uuid.New()
		envID := uuid.New()
		appID := uuid.New()
		fnID := uuid.New()
		runID := ulid.Make()

		cfg := sv2.InitConfig(&sv2.Config{StartedAt: time.Now()})
		md := sv2.Metadata{
			ID: sv2.ID{
				RunID:      runID,
				FunctionID: fnID,
				Tenant:     sv2.Tenant{AccountID: accountID, EnvID: envID, AppID: appID},
			},
			Config: *cfg,
		}

		oq := &orderedQueueOps{}
		shard := &inspectableShard{}
		registry, err := queue.NewSingleShardRegistry(shard)
		require.NoError(t, err)

		e := &executor{
			log:               logger.VoidLogger(),
			queue:             oq,
			shards:            registry,
			smv2:              newSemaphoreTestRunService(md),
			pm:                &stubPauseMgr{consumeResult: state.ConsumePauseResult{DidConsume: true, HasPendingSteps: false}},
			tracerProvider:    tracing.NewNoopTracerProvider(),
			conditionalTracer: telemetrytrace.NoopConditionalTracer(),
			clock:             clockwork.NewRealClock(),
		}

		for _, opcode := range []enums.Opcode{
			enums.OpcodeWaitForEvent,
			enums.OpcodeInvokeFunction,
			enums.OpcodeWaitForSignal,
		} {
			oq.ops = nil
			opStr := opcode.String()
			pause := state.Pause{
				ID:          uuid.New(),
				WorkspaceID: envID,
				Identifier:  sv2.NewPauseIdentifier(md.ID),
				Outgoing:    "wait-step",
				Incoming:    "step",
				DataKey:     "wait-step",
				Opcode:      &opStr,
				Expires:     state.Time(time.Now().Add(time.Hour)),
			}

			err := e.Resume(ctx, pause, execution.ResumeRequest{
				With: map[string]any{"data": "ok"},
			})
			require.NoError(t, err)
			require.Equal(t, []string{"enqueue:" + queue.KindEdge, "dequeue:" + queue.KindPause}, oq.ops,
				"opcode %s must enqueue successor before dequeueing timeout job", opcode)
		}
	})

	t.Run("handleGeneratorInvokeFunction fails on KindPause enqueue error instead of dropping to zero live jobs", func(t *testing.T) {
		enqueueErr := errors.New("queue unavailable")
		published := false
		oq := &orderedQueueOps{enqueueErr: enqueueErr}
		e := &executor{
			log:            logger.VoidLogger(),
			tracerProvider: tracing.NewNoopTracerProvider(),
			pm:             &stubPauseManager{},
			queue:          oq,
			clock:          clockwork.NewRealClock(),
			handleInvokeEvent: func(_ context.Context, _ event.TrackedEvent) error {
				published = true
				return nil
			},
		}

		rc := &mockRunContext{
			md: sv2.Metadata{
				ID:     sv2.ID{RunID: ulid.Make(), FunctionID: uuid.New()},
				Config: *sv2.InitConfig(&sv2.Config{}),
			},
		}
		gen := state.GeneratorOpcode{
			Op:   enums.OpcodeInvokeFunction,
			ID:   "step-invoke",
			Opts: []byte(`{"function_id":"app-child","payload":{"name":"child/event","data":{}}}`),
		}
		edge := queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}}

		err := e.handleGeneratorInvokeFunction(context.Background(), rc, gen, edge, OpcodeGroup{})
		require.ErrorIs(t, err, enqueueErr)
		require.False(t, published, "must not publish invoke event when timeout pause job failed to enqueue")
		require.Equal(t, []string{"enqueue:" + queue.KindPause}, oq.ops)
	})

	t.Run("handleGeneratorSleep enqueues KindSleep before returning and propagates enqueue errors", func(t *testing.T) {
		oq := &orderedQueueOps{}
		e := &executor{
			log:            logger.VoidLogger(),
			tracerProvider: tracing.NewNoopTracerProvider(),
			queue:          oq,
			clock:          clockwork.NewRealClock(),
		}
		rc := &mockRunContext{
			md: sv2.Metadata{
				ID:     sv2.ID{RunID: ulid.Make(), FunctionID: uuid.New()},
				Config: *sv2.InitConfig(&sv2.Config{}),
			},
		}
		gen := state.GeneratorOpcode{
			Op:   enums.OpcodeSleep,
			ID:   "step-sleep",
			Name: "5m",
		}
		edge := queue.PayloadEdge{Edge: inngest.Edge{Incoming: "step"}}

		require.NoError(t, e.handleGeneratorSleep(context.Background(), rc, gen, edge, OpcodeGroup{}))
		require.Equal(t, []string{"enqueue:" + queue.KindSleep}, oq.ops)

		enqueueErr := errors.New("sleep enqueue failed")
		oq.enqueueErr = enqueueErr
		err := e.handleGeneratorSleep(context.Background(), rc, gen, edge, OpcodeGroup{})
		require.ErrorIs(t, err, enqueueErr)
	})
}
