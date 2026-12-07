package executor

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/memory"
	"github.com/inngest/inngest/pkg/cqrs"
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

// startedRunService is a run state store with one run.  it counts metadata
// loads and returns the configured error.
type startedRunService struct {
	sv2.RunService
	md      sv2.Metadata
	loadErr error
	loads   int
}

func (s *startedRunService) LoadMetadata(context.Context, sv2.ID, ...sv2.LoadMetadataOption) (sv2.Metadata, error) {
	s.loads++
	return s.md, s.loadErr
}

// finalize releases the manual-release semaphores of a run that has
// StartedAt in run metadata at the time of the finalize.  the copy from its
// caller does not decide.  a run that is gone has nothing to release,
// because the finalize that deleted it released.
func TestSemaphoresToRelease(t *testing.T) {
	manual := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDFn(uuid.New()),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseManual,
	}
	auto := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDApp(uuid.New()),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseAuto,
	}
	started := time.Now()

	tests := []struct {
		name       string
		semaphores []constraintapi.Semaphore
		callerAt   time.Time
		storedAt   time.Time
		loadErr    error
		want       []constraintapi.Semaphore
		wantLoads  int
	}{
		{
			name:       "run started after the caller loaded metadata",
			semaphores: []constraintapi.Semaphore{auto, manual},
			storedAt:   started,
			want:       []constraintapi.Semaphore{manual},
			wantLoads:  1,
		},
		{
			name:       "run was cancelled before it started",
			semaphores: []constraintapi.Semaphore{manual},
			wantLoads:  1,
		},
		{
			name:       "run was finalized by a different process",
			semaphores: []constraintapi.Semaphore{manual},
			callerAt:   started,
			loadErr:    state.ErrRunNotFound,
			wantLoads:  1,
		},
		{
			name:       "run has no function concurrency",
			semaphores: []constraintapi.Semaphore{auto},
			storedAt:   started,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id := sv2.ID{
				RunID:      ulid.Make(),
				FunctionID: uuid.New(),
			}
			runState := &startedRunService{
				md: sv2.Metadata{
					ID: id,
					Config: sv2.Config{
						Semaphores: tc.semaphores,
						StartedAt:  tc.storedAt,
					},
				},
				loadErr: tc.loadErr,
			}
			e := &executor{
				smv2: runState,
			}

			got := e.semaphoresToRelease(context.Background(), sv2.Metadata{
				ID: id,
				Config: sv2.Config{
					Semaphores: tc.semaphores,
					StartedAt:  tc.callerAt,
				},
			})
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantLoads, runState.loads)
		})
	}
}

// only a start item that carries a manual-release semaphore and has a
// capacity lease took a function concurrency slot.  a retry of a started
// run carries no manual semaphore, and takes none.
func TestTakesFnConcurrencySlot(t *testing.T) {
	manual := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDFn(uuid.New()),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseManual,
	}
	auto := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDApp(uuid.New()),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseAuto,
	}
	lease := &queue.CapacityLease{
		LeaseID: ulid.Make(),
	}

	tests := []struct {
		name       string
		kind       string
		semaphores []constraintapi.Semaphore
		lease      *queue.CapacityLease
		want       bool
	}{
		{
			name:       "start item with a manual semaphore",
			kind:       queue.KindStart,
			semaphores: []constraintapi.Semaphore{auto, manual},
			lease:      lease,
			want:       true,
		},
		{
			name:       "retry of a started run",
			kind:       queue.KindStart,
			semaphores: []constraintapi.Semaphore{auto},
			lease:      lease,
		},
		{
			name:       "not a start item",
			kind:       queue.KindEdge,
			semaphores: []constraintapi.Semaphore{manual},
			lease:      lease,
		},
		{
			name:       "no capacity lease",
			kind:       queue.KindStart,
			semaphores: []constraintapi.Semaphore{manual},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := takesFnConcurrencySlot(queue.Item{
				Kind:       tc.kind,
				Semaphores: tc.semaphores,
				RunInfo: &queue.RunInfo{
					CapacityLease: tc.lease,
				},
			})
			require.Equal(t, tc.want, got)
		})
	}
}

// semaphoreTestRunService is an in-memory RunService + FinalizationClaimAdapter
// that records ordering of claim/delete operations and returns ErrRunNotFound
// once deleted.
type semaphoreTestRunService struct {
	sv2.RunService
	mu         sync.Mutex
	md         sv2.Metadata
	evts       []json.RawMessage
	exists     bool
	claimCalls int
	deleted    bool
	ops        []string
	onDelete   func()
}

func newSemaphoreTestRunService(md sv2.Metadata) *semaphoreTestRunService {
	return &semaphoreTestRunService{
		md:     md,
		evts:   []json.RawMessage{json.RawMessage(`{"name":"test/event","data":{"customer_id":"cust-1"}}`)},
		exists: true,
	}
}

func (s *semaphoreTestRunService) LoadMetadata(_ context.Context, _ sv2.ID, _ ...sv2.LoadMetadataOption) (sv2.Metadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.exists {
		return sv2.Metadata{}, state.ErrRunNotFound
	}
	return s.md, nil
}

func (s *semaphoreTestRunService) LoadEvents(_ context.Context, _ sv2.ID) ([]json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.exists {
		return nil, state.ErrEventNotFound
	}
	return s.evts, nil
}

func (s *semaphoreTestRunService) LoadDefers(_ context.Context, _ sv2.ID) (map[string]sv2.Defer, error) {
	return nil, nil
}

func (s *semaphoreTestRunService) ClaimFinalization(_ context.Context, _ sv2.Metadata) (sv2.FinalizationClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claimCalls++
	s.ops = append(s.ops, "claim")
	return sv2.NewFinalizationClaim(s.claimCalls == 1, nil), nil
}

func (s *semaphoreTestRunService) Delete(_ context.Context, _ sv2.ID, _ ...sv2.DeleteOption) error {
	s.mu.Lock()
	s.exists = false
	s.deleted = true
	s.ops = append(s.ops, "delete")
	cb := s.onDelete
	s.mu.Unlock()
	if cb != nil {
		cb()
	}
	return nil
}

// faultSemaphoreManager wraps a real constraintapi.SemaphoreManager and allows
// injecting per-semaphore release failures and observing release calls.
type faultSemaphoreManager struct {
	constraintapi.SemaphoreManager
	mu          sync.Mutex
	failByID    map[string]error
	releaseKeys []string
	onRelease   func(name string)
}

func (f *faultSemaphoreManager) ReleaseSemaphore(ctx context.Context, accountID uuid.UUID, name, evaluatedKeyHash, idempotencyKey string, weight int64) error {
	f.mu.Lock()
	f.releaseKeys = append(f.releaseKeys, idempotencyKey)
	err := f.failByID[name]
	cb := f.onRelease
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if err := f.SemaphoreManager.ReleaseSemaphore(ctx, accountID, name, evaluatedKeyHash, idempotencyKey, weight); err != nil {
		return err
	}
	if cb != nil {
		cb(name)
	}
	return nil
}

// acquireManualSemaphores sets capacity and acquires `runs` leases holding all
// given manual semaphores on a real in-memory constraint manager.
func acquireManualSemaphores(t *testing.T, m *memory.Manager, accountID, envID, fnID uuid.UUID, sems []constraintapi.Semaphore, runs int) {
	t.Helper()
	ctx := context.Background()
	constraints := make([]constraintapi.ConstraintItem, 0, len(sems))
	for _, s := range sems {
		_, err := m.SetCapacity(ctx, accountID, s.ID, "cap-"+s.ID, int64(runs+5)*s.Weight)
		require.NoError(t, err)
		sc := constraintapi.SemaphoreConstraint{
			ID:               s.ID,
			EvaluatedKeyHash: s.EvaluatedKeyHash,
			Weight:           s.Weight,
			Release:          s.Release,
		}
		constraints = append(constraints, constraintapi.ConstraintItem{
			Kind:      constraintapi.ConstraintKindSemaphore,
			Semaphore: &sc,
		})
	}
	cfg := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Semaphores:      sems,
	}
	for i := 0; i < runs; i++ {
		resp, err := m.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
			AccountID:            accountID,
			EnvID:                envID,
			FunctionID:           fnID,
			IdempotencyKey:       "acq-" + ulid.Make().String(),
			Constraints:          constraints,
			Amount:               1,
			Configuration:        cfg,
			LeaseIdempotencyKeys: []string{"lease-" + ulid.Make().String()},
			CurrentTime:          time.Now(),
			Duration:             30 * time.Second,
			MaximumLifetime:      time.Hour,
			Source:               constraintapi.LeaseSource{Service: constraintapi.ServiceExecutor, Location: constraintapi.CallerLocationItemLease},
		})
		require.NoError(t, err)
		require.Len(t, resp.Leases, 1)
	}
}

func TestFinalizeReleasesMultipleManualSemaphoresIdempotently(t *testing.T) {
	ctx := context.Background()
	m, err := memory.NewManager(memory.WithShardName("test"), memory.WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })

	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	runID := ulid.Make()

	semFn := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDFn(fnID),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseManual,
	}
	semKeyed := constraintapi.Semaphore{
		ID:               constraintapi.SemaphoreIDFnKey(fnID, "event.data.customer_id"),
		EvaluatedKeyHash: "cust-1-hash",
		Weight:           2,
		Release:          constraintapi.SemaphoreReleaseManual,
	}
	semAuto := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDApp(appID),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseAuto,
	}

	// Acquire 2 runs so neither counter clamps at zero on release.
	acquireManualSemaphores(t, m, accountID, envID, fnID, []constraintapi.Semaphore{semFn, semKeyed, semAuto}, 2)

	cfg := sv2.InitConfig(&sv2.Config{
		StartedAt:  time.Now().Add(-time.Second),
		Semaphores: []constraintapi.Semaphore{semFn, semKeyed, semAuto},
	})
	cfg.SetFunctionSlug("app-fn")
	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      runID,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: accountID,
				EnvID:     envID,
				AppID:     appID,
			},
		},
		Config: *cfg,
	}

	runState := newSemaphoreTestRunService(md)
	e := &executor{
		log:              logger.VoidLogger(),
		smv2:             runState,
		shards:           missingShardRegistry{},
		tracerProvider:   tracing.NewNoopTracerProvider(),
		semaphoreManager: m,
	}

	opts := execution.FinalizeOpts{
		Metadata: md,
		Response: execution.FinalizeResponse{
			Type:           execution.FinalizeResponseDriver,
			DriverResponse: state.DriverResponse{StatusCode: 200},
		},
		Optional: execution.FinalizeOptional{
			FnSlug: "app-fn",
			Reason: "test",
		},
	}

	require.NoError(t, e.Finalize(ctx, opts))

	_, uFn, err := m.GetCapacity(ctx, accountID, semFn.ID, semFn.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(1), uFn, "first manual semaphore usage must decrement from 2 to 1")

	_, uKeyed, err := m.GetCapacity(ctx, accountID, semKeyed.ID, semKeyed.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(2), uKeyed, "second manual semaphore usage must decrement from 4 to 2 without colliding on runID")

	_, uAuto, err := m.GetCapacity(ctx, accountID, semAuto.ID, semAuto.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(2), uAuto, "auto-release semaphore must not be touched by Finalize")

	// Simulate a retry when metadata is still present (e.g. Delete failed previously):
	// releasing again for the same run must be idempotent for every semaphore.
	runState.mu.Lock()
	runState.exists = true
	runState.mu.Unlock()

	require.NoError(t, e.Finalize(ctx, opts))

	_, uFn, err = m.GetCapacity(ctx, accountID, semFn.ID, semFn.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(1), uFn, "retry must not double-decrement first manual semaphore")

	_, uKeyed, err = m.GetCapacity(ctx, accountID, semKeyed.ID, semKeyed.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(2), uKeyed, "retry must not double-decrement second manual semaphore")
}

func TestFinalizeReturnsReleaseErrorBeforeClaimAndDelete(t *testing.T) {
	ctx := context.Background()
	m, err := memory.NewManager(memory.WithShardName("test"), memory.WithSweepInterval(0))
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Close() })

	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	runID := ulid.Make()

	sem1 := constraintapi.Semaphore{
		ID:      constraintapi.SemaphoreIDFn(fnID),
		Weight:  1,
		Release: constraintapi.SemaphoreReleaseManual,
	}
	sem2 := constraintapi.Semaphore{
		ID:               constraintapi.SemaphoreIDFnKey(fnID, "event.data.customer_id"),
		EvaluatedKeyHash: "cust-1-hash",
		Weight:           1,
		Release:          constraintapi.SemaphoreReleaseManual,
	}

	acquireManualSemaphores(t, m, accountID, envID, fnID, []constraintapi.Semaphore{sem1, sem2}, 2)

	releaseErr := errors.New("constraint store unavailable")
	faultSM := &faultSemaphoreManager{
		SemaphoreManager: m,
		failByID: map[string]error{
			sem2.ID: releaseErr,
		},
	}

	cfg := sv2.InitConfig(&sv2.Config{
		StartedAt:  time.Now().Add(-time.Second),
		Semaphores: []constraintapi.Semaphore{sem1, sem2},
	})
	cfg.SetFunctionSlug("app-fn")
	md := sv2.Metadata{
		ID: sv2.ID{
			RunID:      runID,
			FunctionID: fnID,
			Tenant: sv2.Tenant{
				AccountID: accountID,
				EnvID:     envID,
				AppID:     appID,
			},
		},
		Config: *cfg,
	}

	runState := newSemaphoreTestRunService(md)
	var finishCalls atomic.Int32
	e := &executor{
		log:              logger.VoidLogger(),
		smv2:             runState,
		shards:           missingShardRegistry{},
		tracerProvider:   tracing.NewNoopTracerProvider(),
		semaphoreManager: faultSM,
		finishHandler: func(context.Context, sv2.ID, []event.Event) error {
			finishCalls.Add(1)
			return nil
		},
	}

	opts := execution.FinalizeOpts{
		Metadata: md,
		Response: execution.FinalizeResponse{
			Type:           execution.FinalizeResponseDriver,
			DriverResponse: state.DriverResponse{StatusCode: 200},
		},
		Optional: execution.FinalizeOptional{
			FnSlug: "app-fn",
			Reason: "test",
		},
	}

	// First attempt fails on sem2: Finalize MUST return error before claimFinalization and Delete.
	err = e.Finalize(ctx, opts)
	require.Error(t, err)
	require.ErrorIs(t, err, errSemaphoreRelease)
	require.ErrorContains(t, err, releaseErr.Error())

	runState.mu.Lock()
	require.Equal(t, 0, runState.claimCalls, "claimFinalization must not be called when release fails")
	require.False(t, runState.deleted, "smv2.Delete must not be called when release fails")
	require.True(t, runState.exists, "run metadata must remain intact in state store for durable retry")
	runState.mu.Unlock()
	require.Zero(t, finishCalls.Load(), "finish handler must not run when release fails")

	// sem1 succeeded, sem2 is still held.
	_, u1, err := m.GetCapacity(ctx, accountID, sem1.ID, sem1.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(1), u1)
	_, u2, err := m.GetCapacity(ctx, accountID, sem2.ID, sem2.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(2), u2)

	// Recover semaphore manager and retry Finalize: sem1 must stay idempotent,
	// sem2 must release, and claim + Delete + finishHandler must now succeed.
	faultSM.mu.Lock()
	delete(faultSM.failByID, sem2.ID)
	faultSM.mu.Unlock()

	require.NoError(t, e.Finalize(ctx, opts))

	_, u1, err = m.GetCapacity(ctx, accountID, sem1.ID, sem1.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(1), u1, "already-released semaphore must not double-decrement on retry")
	_, u2, err = m.GetCapacity(ctx, accountID, sem2.ID, sem2.EvaluatedKeyHash)
	require.NoError(t, err)
	require.Equal(t, int64(1), u2, "previously-failed semaphore must release on retry")

	runState.mu.Lock()
	require.Equal(t, 1, runState.claimCalls, "claimFinalization must run once after release succeeds")
	require.True(t, runState.deleted, "smv2.Delete must run after release succeeds")
	runState.mu.Unlock()
	require.Equal(t, int32(1), finishCalls.Load())
}

type stubCancellationChecker struct {
	cancel *cqrs.Cancellation
}

func (c stubCancellationChecker) IsCancelled(context.Context, uuid.UUID, uuid.UUID, ulid.ULID, map[string]any) (*cqrs.Cancellation, error) {
	return c.cancel, nil
}

type stubFunctionLoader struct {
	fn *inngest.Function
}

func (l stubFunctionLoader) LoadFunction(context.Context, uuid.UUID, uuid.UUID) (*state.ExecutorFunction, error) {
	return &state.ExecutorFunction{Function: l.fn}, nil
}

func TestExecuteValidationStopReleasesManualSemaphoresBeforeDelete(t *testing.T) {
	newEnv := func(t *testing.T, started bool, stepCount int, stepLimit int, cancel bool) (
		*executor, *memory.Manager, *faultSemaphoreManager, *semaphoreTestRunService,
		state.Identifier, queue.Item, inngest.Edge, constraintapi.Semaphore, *[]string, *sync.Mutex,
	) {
		t.Helper()
		m, err := memory.NewManager(memory.WithShardName("test"), memory.WithSweepInterval(0))
		require.NoError(t, err)
		t.Cleanup(func() { _ = m.Close() })

		accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		runID := ulid.Make()
		sem := constraintapi.Semaphore{
			ID:      constraintapi.SemaphoreIDFn(fnID),
			Weight:  1,
			Release: constraintapi.SemaphoreReleaseManual,
		}
		acquireManualSemaphores(t, m, accountID, envID, fnID, []constraintapi.Semaphore{sem}, 2)

		var startedAt time.Time
		if started {
			startedAt = time.Now().Add(-time.Second)
		}
		cfg := sv2.InitConfig(&sv2.Config{
			StartedAt:  startedAt,
			Semaphores: []constraintapi.Semaphore{sem},
		})
		cfg.SetFunctionSlug("app-fn")
		md := sv2.Metadata{
			ID: sv2.ID{
				RunID:      runID,
				FunctionID: fnID,
				Tenant: sv2.Tenant{
					AccountID: accountID,
					EnvID:     envID,
					AppID:     appID,
				},
			},
			Config: *cfg,
			Metrics: sv2.RunMetrics{
				StepCount: stepCount,
			},
		}

		var orderMu sync.Mutex
		var order []string
		runState := newSemaphoreTestRunService(md)
		runState.onDelete = func() {
			orderMu.Lock()
			order = append(order, "delete")
			orderMu.Unlock()
		}
		faultSM := &faultSemaphoreManager{
			SemaphoreManager: m,
			failByID:         map[string]error{},
			onRelease: func(string) {
				orderMu.Lock()
				order = append(order, "release")
				orderMu.Unlock()
			},
		}

		e := &executor{
			log:               logger.VoidLogger(),
			smv2:              runState,
			fl:                stubFunctionLoader{fn: &inngest.Function{ID: fnID, Slug: "app-fn"}},
			shards:            missingShardRegistry{},
			tracerProvider:    tracing.NewNoopTracerProvider(),
			conditionalTracer: telemetrytrace.NoopConditionalTracer(),
			semaphoreManager:  faultSM,
			clock:             clockwork.NewRealClock(),
		}
		if stepLimit > 0 {
			e.steplimit = func(sv2.ID) int { return stepLimit }
		}
		if cancel {
			e.cancellationChecker = stubCancellationChecker{
				cancel: &cqrs.Cancellation{ID: ulid.Make()},
			}
			// Wait long enough for Cancel -> Finalize semaphore retries (~1.5s) to
			// complete synchronously so checkCancellation returns cancelled=true.
			e.cancellationCheckDeadline = 5 * time.Second
		}

		id := state.Identifier{
			RunID:       runID,
			WorkflowID:  fnID,
			AccountID:   accountID,
			WorkspaceID: envID,
			AppID:       appID,
		}
		item := queue.Item{
			Kind:        queue.KindEdge,
			WorkspaceID: envID,
			Identifier:  id,
		}
		edge := inngest.Edge{Incoming: "step-1", Outgoing: inngest.TriggerName}
		return e, m, faultSM, runState, id, item, edge, sem, &order, &orderMu
	}

	t.Run("stopWithoutRetry preserves state on release failure and releases before delete on recovery", func(t *testing.T) {
		ctx := context.Background()
		e, m, faultSM, runState, id, item, edge, sem, order, orderMu := newEnv(t, true, 5, 5, false)

		releaseErr := errors.New("semaphore backend down")
		faultSM.failByID[sem.ID] = releaseErr

		// First attempt: release fails -> Execute returns error and MUST NOT delete state.
		_, err := e.Execute(ctx, id, item, edge)
		require.Error(t, err)
		require.ErrorIs(t, err, errSemaphoreRelease)
		require.ErrorContains(t, err, releaseErr.Error())

		runState.mu.Lock()
		require.False(t, runState.deleted, "state must not be deleted when semaphore release fails")
		require.True(t, runState.exists)
		runState.mu.Unlock()

		_, usage, err := m.GetCapacity(ctx, id.AccountID, sem.ID, sem.EvaluatedKeyHash)
		require.NoError(t, err)
		require.Equal(t, int64(2), usage)

		// Recover and retry: semaphore must be released BEFORE state deletion.
		faultSM.mu.Lock()
		delete(faultSM.failByID, sem.ID)
		faultSM.mu.Unlock()

		_, err = e.Execute(ctx, id, item, edge)
		require.NoError(t, err)

		_, usage, err = m.GetCapacity(ctx, id.AccountID, sem.ID, sem.EvaluatedKeyHash)
		require.NoError(t, err)
		require.Equal(t, int64(1), usage, "manual semaphore must be released")

		runState.mu.Lock()
		require.True(t, runState.deleted, "state must be deleted after semaphore release")
		runState.mu.Unlock()

		orderMu.Lock()
		require.GreaterOrEqual(t, len(*order), 2)
		require.Equal(t, "release", (*order)[0], "semaphore release must happen before state deletion")
		require.Equal(t, "delete", (*order)[1])
		orderMu.Unlock()
	})

	t.Run("cancelled run preserves state on release failure and releases before delete on recovery", func(t *testing.T) {
		ctx := context.Background()
		e, m, faultSM, runState, id, item, edge, sem, order, orderMu := newEnv(t, true, 0, 0, true)

		releaseErr := errors.New("semaphore backend down")
		faultSM.failByID[sem.ID] = releaseErr

		// First attempt: checkCancellation triggers Cancel -> Finalize fails to release;
		// Execute's cancelled branch MUST ALSO refuse to delete state and return the error.
		_, err := e.Execute(ctx, id, item, edge)
		require.Error(t, err)
		require.ErrorIs(t, err, errSemaphoreRelease)
		require.ErrorContains(t, err, releaseErr.Error())

		runState.mu.Lock()
		require.False(t, runState.deleted, "state must not be deleted when semaphore release fails on cancelled run")
		require.True(t, runState.exists)
		runState.mu.Unlock()

		// Recover and retry: semaphore releases BEFORE state is deleted.
		faultSM.mu.Lock()
		delete(faultSM.failByID, sem.ID)
		faultSM.mu.Unlock()

		_, err = e.Execute(ctx, id, item, edge)
		require.NoError(t, err)

		_, usage, err := m.GetCapacity(ctx, id.AccountID, sem.ID, sem.EvaluatedKeyHash)
		require.NoError(t, err)
		require.Equal(t, int64(1), usage, "manual semaphore must be released on cancelled run")

		runState.mu.Lock()
		require.True(t, runState.deleted)
		runState.mu.Unlock()

		orderMu.Lock()
		require.GreaterOrEqual(t, len(*order), 2)
		require.Equal(t, "release", (*order)[0], "semaphore release must happen before state deletion")
		require.Equal(t, "delete", (*order)[1])
		orderMu.Unlock()
	})

	t.Run("cancelled unstarted Start job does not double-release before KeepManualSemaphores", func(t *testing.T) {
		ctx := context.Background()
		e, m, faultSM, runState, id, item, edge, sem, _, _ := newEnv(t, false, 0, 0, true)
		item.Kind = queue.KindStart
		item.Semaphores = []constraintapi.Semaphore{sem}

		_, err := e.Execute(ctx, id, item, edge)
		require.NoError(t, err)

		// KeepManualSemaphores was never called (run never started), so the queue's
		// capacity lease release (ForceReleaseSemaphores) owns releasing this slot.
		// Execute must NOT call ReleaseSemaphore directly.
		faultSM.mu.Lock()
		require.Empty(t, faultSM.releaseKeys, "unstarted run must not call ReleaseSemaphore directly")
		faultSM.mu.Unlock()

		_, usage, err := m.GetCapacity(ctx, id.AccountID, sem.ID, sem.EvaluatedKeyHash)
		require.NoError(t, err)
		require.Equal(t, int64(2), usage)

		runState.mu.Lock()
		require.True(t, runState.deleted)
		runState.mu.Unlock()
	})
}
