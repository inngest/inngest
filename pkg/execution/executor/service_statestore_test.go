package executor

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/config"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	execstatestore "github.com/inngest/inngest/pkg/execution/state/statestore"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/pubsub"
	"github.com/inngest/inngest/pkg/statestore/engine"
	itrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type statestoreTestCQRS struct {
	cqrs.Manager
	fns []inngest.Function
}

func (c statestoreTestCQRS) Functions(_ context.Context) ([]inngest.Function, error) {
	return c.fns, nil
}

func (c statestoreTestCQRS) LoadFunction(_ context.Context, _, fnID uuid.UUID) (*state.ExecutorFunction, error) {
	for _, fn := range c.fns {
		if fn.ID == fnID {
			f := fn
			return &state.ExecutorFunction{Function: &f}, nil
		}
	}
	return nil, fmt.Errorf("function not found: %s", fnID)
}

type statestoreTestPublisher struct {
	mu       sync.Mutex
	messages []pubsub.Message
}

func (p *statestoreTestPublisher) Publish(_ context.Context, _ string, m pubsub.Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.messages = append(p.messages, m)
	return nil
}

func (p *statestoreTestPublisher) Close(_ context.Context) error {
	return nil
}

func newStatestoreRunServiceForTest(t *testing.T, opts ...execstatestore.Option) *execstatestore.Service {
	t.Helper()
	eng, err := engine.New(
		engine.WithKeyTTL(consts.FunctionIdempotencyPeriod),
		engine.WithClaimTTL(consts.FunctionIdempotencyPeriod),
		engine.WithArenaBytes(16<<20),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, eng.Close())
	})
	return execstatestore.NewEngineService(eng, opts...)
}

func createStatestoreRun(t *testing.T, runSvc sv2.RunService, id sv2.ID, startedAt time.Time, rawEvent string) {
	t.Helper()
	_, err := runSvc.Create(t.Context(), sv2.CreateState{
		Metadata: sv2.Metadata{
			ID: id,
			Config: *sv2.InitConfig(&sv2.Config{
				FunctionVersion: 1,
				ScheduledAt:     time.Now().UTC().Truncate(time.Millisecond),
				StartedAt:       startedAt,
				EventIDs:        []ulid.ULID{ulid.Make()},
			}),
		},
		Events: []json.RawMessage{json.RawMessage(rawEvent)},
	})
	require.NoError(t, err)
}

func TestServiceWithStatestoreEndToEnd(t *testing.T) {
	// Pre-initialize the package-level user tracer before finishHandler's
	// errgroup goroutines read it concurrently.
	_ = itrace.UserTracer()

	ctx := logger.WithStdlib(t.Context(), logger.VoidLogger())
	rc, registry := newBulkCancellationQueue(t)
	rq, err := queue.New(ctx, "statestore-test", registry)
	require.NoError(t, err)
	unsharded := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	pauseMgr := pauses.NewPauseStoreManager(unsharded)

	runSvc := newStatestoreRunServiceForTest(t, execstatestore.WithPauseDeleter(pauseMgr))

	fnID := uuid.New()
	appID := uuid.New()
	finishTimeout := "1s"
	startTimeout := "1s"
	fn := inngest.Function{
		ID:              fnID,
		Slug:            "test-statestore-fn",
		Name:            "Test Statestore Fn",
		FunctionVersion: 1,
		Timeouts: &inngest.Timeouts{
			Start:  &startTimeout,
			Finish: &finishTimeout,
		},
	}
	data := statestoreTestCQRS{fns: []inngest.Function{fn}}
	pub := &statestoreTestPublisher{}

	exec, err := NewExecutor(
		WithStateManager(runSvc),
		WithPauseManager(pauseMgr),
		WithQueue(rq),
		WithShardRegistry(registry),
		WithFunctionLoader(data),
		WithLogger(logger.VoidLogger()),
	)
	require.NoError(t, err)

	conf := config.Config{
		EventStream: config.EventStream{
			Service: config.MessagingService{
				Concrete: config.InMemoryMessaging{},
			},
		},
	}

	svc, err := NewService(
		conf,
		WithExecutionManager(data),
		WithState(runSvc),
		WithServiceQueueProcessor(rq),
		WithServiceExecutor(exec),
		WithServiceLogger(logger.VoidLogger()),
		WithServiceShardRegistry(registry),
		WithServicePublisher(pub),
	)
	require.NoError(t, err)

	t.Run("finish timeout eager cancellation cancels and deletes run in statestore", func(t *testing.T) {
		runID := ulid.Make()
		id := sv2.ID{
			RunID:      runID,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: consts.DevServerAccountID,
				EnvID:     consts.DevServerEnvID,
				AppID:     appID,
			},
		}
		createStatestoreRun(t, runSvc, id, time.Now().Add(-5*time.Second).UTC().Truncate(time.Millisecond), `{"name":"test/finish","data":{"ok":true}}`)

		c := cqrs.Cancellation{
			ID:          ulid.Make(),
			AccountID:   id.Tenant.AccountID,
			WorkspaceID: id.Tenant.EnvID,
			AppID:       id.Tenant.AppID,
			FunctionID:  fnID,
			Kind:        enums.CancellationKindFinishTimeout,
			TargetID:    runID.String(),
		}
		payload, err := json.Marshal(c)
		require.NoError(t, err)

		require.NoError(t, svc.handleCancel(ctx, queue.Item{
			JobID:   new("finish-timeout-job"),
			Kind:    queue.KindCancel,
			Payload: json.RawMessage(payload),
		}))

		exists, err := runSvc.Exists(ctx, id)
		require.NoError(t, err)
		require.False(t, exists, "cancelled run should be finalized and removed from statestore")

		// A duplicate timeout cancellation after deletion is a no-op.
		require.NoError(t, svc.handleCancel(ctx, queue.Item{
			JobID:   new("finish-timeout-job-dup"),
			Kind:    queue.KindCancel,
			Payload: json.RawMessage(payload),
		}))
	})

	t.Run("start timeout skips started run and cancels expired unstarted run", func(t *testing.T) {
		// Unstarted run whose ULID timestamp is past startTimeout.
		expiredRunID := ulid.MustNew(ulid.Timestamp(time.Now().Add(-5*time.Second)), rand.Reader)
		expiredID := sv2.ID{
			RunID:      expiredRunID,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: consts.DevServerAccountID,
				EnvID:     consts.DevServerEnvID,
				AppID:     appID,
			},
		}
		createStatestoreRun(t, runSvc, expiredID, time.Time{}, `{"name":"test/start","data":{"expired":true}}`)

		expiredCancel := cqrs.Cancellation{
			ID:          ulid.Make(),
			AccountID:   expiredID.Tenant.AccountID,
			WorkspaceID: expiredID.Tenant.EnvID,
			AppID:       expiredID.Tenant.AppID,
			FunctionID:  fnID,
			Kind:        enums.CancellationKindStartTimeout,
			TargetID:    expiredRunID.String(),
		}
		expiredPayload, err := json.Marshal(expiredCancel)
		require.NoError(t, err)
		require.NoError(t, svc.handleCancel(ctx, queue.Item{
			JobID:   new("start-timeout-expired"),
			Kind:    queue.KindCancel,
			Payload: json.RawMessage(expiredPayload),
		}))

		exists, err := runSvc.Exists(ctx, expiredID)
		require.NoError(t, err)
		require.False(t, exists, "expired unstarted run should be cancelled in statestore")

		// Started run with old ULID timestamp must NOT be cancelled by start timeout.
		startedRunID := ulid.MustNew(ulid.Timestamp(time.Now().Add(-5*time.Second)), rand.Reader)
		startedID := sv2.ID{
			RunID:      startedRunID,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: consts.DevServerAccountID,
				EnvID:     consts.DevServerEnvID,
				AppID:     appID,
			},
		}
		createStatestoreRun(t, runSvc, startedID, time.Now().Add(-2*time.Second).UTC().Truncate(time.Millisecond), `{"name":"test/start","data":{"started":true}}`)

		startedCancel := cqrs.Cancellation{
			ID:          ulid.Make(),
			AccountID:   startedID.Tenant.AccountID,
			WorkspaceID: startedID.Tenant.EnvID,
			AppID:       startedID.Tenant.AppID,
			FunctionID:  fnID,
			Kind:        enums.CancellationKindStartTimeout,
			TargetID:    startedRunID.String(),
		}
		startedPayload, err := json.Marshal(startedCancel)
		require.NoError(t, err)
		require.NoError(t, svc.handleCancel(ctx, queue.Item{
			JobID:   new("start-timeout-started"),
			Kind:    queue.KindCancel,
			Payload: json.RawMessage(startedPayload),
		}))

		exists, err = runSvc.Exists(ctx, startedID)
		require.NoError(t, err)
		require.True(t, exists, "already-started run must not be cancelled by start timeout")
	})

	t.Run("bulk cancellation evaluates If expression against events in statestore", func(t *testing.T) {
		from := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
		matchingRun := ulid.MustNew(ulid.Timestamp(from.Add(time.Second)), rand.Reader)
		skippedRun := ulid.MustNew(ulid.Timestamp(from.Add(2*time.Second)), rand.Reader)

		matchingID := sv2.ID{
			RunID:      matchingRun,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: consts.DevServerAccountID,
				EnvID:     consts.DevServerEnvID,
				AppID:     appID,
			},
		}
		skippedID := sv2.ID{
			RunID:      skippedRun,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: consts.DevServerAccountID,
				EnvID:     consts.DevServerEnvID,
				AppID:     appID,
			},
		}

		for _, tc := range []struct {
			id  sv2.ID
			at  time.Time
			evt string
		}{
			{matchingID, from.Add(time.Second), `{"name":"test/bulk","data":{"cancel":true}}`},
			{skippedID, from.Add(2 * time.Second), `{"name":"test/bulk","data":{"cancel":false}}`},
		} {
			createStatestoreRun(t, runSvc, tc.id, time.Time{}, tc.evt)
			require.NoError(t, rq.Enqueue(ctx, queue.Item{
				JobID:       new(tc.id.RunID.String()),
				Kind:        queue.KindStart,
				WorkspaceID: tc.id.Tenant.EnvID,
				Identifier: state.Identifier{
					AccountID:   tc.id.Tenant.AccountID,
					WorkspaceID: tc.id.Tenant.EnvID,
					AppID:       tc.id.Tenant.AppID,
					WorkflowID:  fnID,
					RunID:       tc.id.RunID,
				},
			}, tc.at, queue.EnqueueOpts{}))
		}

		c := cqrs.Cancellation{
			ID:            ulid.Make(),
			AccountID:     consts.DevServerAccountID,
			WorkspaceID:   consts.DevServerEnvID,
			FunctionID:    fnID,
			Kind:          enums.CancellationKindBulkRun,
			StartedAfter:  &from,
			StartedBefore: from.Add(time.Minute),
			If:            new("event.data.cancel == true"),
		}
		require.NoError(t, svc.handleEagerCancelBulkRun(ctx, c))

		matchingExists, err := runSvc.Exists(ctx, matchingID)
		require.NoError(t, err)
		require.False(t, matchingExists, "matching run should be cancelled and deleted from statestore")

		skippedExists, err := runSvc.Exists(ctx, skippedID)
		require.NoError(t, err)
		require.True(t, skippedExists, "non-matching run should remain in statestore")
	})

	t.Run("final queue routing error deletes run state in statestore", func(t *testing.T) {
		runID := ulid.Make()
		id := sv2.ID{
			RunID:      runID,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: consts.DevServerAccountID,
				EnvID:     consts.DevServerEnvID,
				AppID:     appID,
			},
		}
		createStatestoreRun(t, runSvc, id, time.Time{}, `{"name":"test/routing","data":{}}`)

		exists, err := runSvc.Exists(ctx, id)
		require.NoError(t, err)
		require.True(t, exists)

		maxAttempts := 2
		svc.deleteStateOnFinalRoutingError(ctx, queue.Item{
			Attempt:     maxAttempts - 1,
			MaxAttempts: &maxAttempts,
		}, &ScheduleQueueRoutingError{
			ID:  id,
			Err: queue.ErrQueueShardNotFound,
		})

		exists, err = runSvc.Exists(ctx, id)
		require.NoError(t, err)
		require.False(t, exists, "run state should be deleted from statestore on final routing error")
	})
}
