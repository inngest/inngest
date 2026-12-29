package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/execution/queue"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type semaphoreOwnerRecorder struct {
	constraintapi.OwnedSemaphoreCapacityManager
	closed    []constraintapi.SemaphoreOwner
	accountID uuid.UUID
}

func (r *semaphoreOwnerRecorder) CloseSemaphoreOwner(_ context.Context, accountID uuid.UUID, owner constraintapi.SemaphoreOwner) error {
	r.closed = append(r.closed, owner)
	r.accountID = accountID
	return nil
}

func TestCloseRunSemaphoreOwnerBeforeStartedAt(t *testing.T) {
	manager := &semaphoreOwnerRecorder{}
	e := &executor{capacityManager: manager}
	runID, accountID := ulid.Make(), uuid.New()
	md := sv2.Metadata{ID: sv2.ID{RunID: runID, Tenant: sv2.Tenant{AccountID: accountID}}}

	md.Config.Semaphores = []constraintapi.Semaphore{{Release: constraintapi.SemaphoreReleaseManual}}
	require.NoError(t, e.closeRunSemaphoreOwner(t.Context(), md))
	require.Empty(t, manager.closed)

	owner := constraintapi.RunSemaphoreOwner(runID)
	md.Config.SemaphoreOwner = &owner
	require.True(t, md.Config.StartedAt.IsZero())
	require.Empty(t, e.semaphoresToRelease(t.Context(), md), "the legacy finalizer must leave owned manual slots alone")
	require.NoError(t, e.closeRunSemaphoreOwner(t.Context(), md))
	require.Equal(t, []constraintapi.SemaphoreOwner{constraintapi.RunSemaphoreOwner(runID)}, manager.closed)
	require.Equal(t, accountID, manager.accountID)
}

type semaphoreOwnerRunState struct {
	sv2.RunService
	exists bool
	err    error
}

func (s semaphoreOwnerRunState) Exists(context.Context, sv2.ID) (bool, error) {
	return s.exists, s.err
}

func TestSemaphoreOwnerReconciliationChecksRunState(t *testing.T) {
	unavailable := errors.New("state unavailable")
	for _, tc := range []struct {
		name     string
		state    semaphoreOwnerRunState
		terminal bool
	}{
		{name: "live or sleeping", state: semaphoreOwnerRunState{exists: true}},
		{name: "state lookup failed", state: semaphoreOwnerRunState{err: unavailable}},
		{name: "state deleted", terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &executor{smv2: tc.state}
			terminal, err := e.isSemaphoreOwnerTerminal(t.Context(), constraintapi.SemaphoreOwnerRecord{
				Owner: constraintapi.RunSemaphoreOwner(ulid.Make()),
			})
			require.ErrorIs(t, err, tc.state.err)
			require.Equal(t, tc.terminal, terminal)
		})
	}
}

type waitingSemaphoreOwnerQueue struct {
	queue.QueueProcessor
}

func (waitingSemaphoreOwnerQueue) Run(ctx context.Context, _ queue.RunFunc) error {
	<-ctx.Done()
	return ctx.Err()
}

type semaphoreOwnerReconcileRecorder struct {
	constraintapi.OwnedSemaphoreCapacityManager
	reconciled chan struct{}
}

func (r semaphoreOwnerReconcileRecorder) ReconcileSemaphoreOwners(context.Context, constraintapi.SemaphoreOwnerCursor, func(context.Context, constraintapi.SemaphoreOwnerRecord) (bool, error)) (constraintapi.SemaphoreOwnerCursor, error) {
	r.reconciled <- struct{}{}
	return constraintapi.SemaphoreOwnerCursor{}, nil
}

func TestSemaphoreOwnerReconciliationRunsWithoutOwnedAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	clock := clockwork.NewFakeClock()
	manager := semaphoreOwnerReconcileRecorder{reconciled: make(chan struct{}, 1)}
	s := &Service{
		exec:           &executor{clock: clock, capacityManager: manager},
		queueProcessor: waitingSemaphoreOwnerQueue{},
		log:            logger.StdlibLogger(ctx),
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	require.NoError(t, clock.BlockUntilContext(ctx, 1))
	clock.Advance(15 * time.Second)
	select {
	case <-manager.reconciled:
	case <-ctx.Done():
		t.Fatal("executor did not reconcile existing semaphore owners")
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestDurableSemaphoreOwnershipOptIn(t *testing.T) {
	eligible, other := uuid.New(), uuid.New()
	run := ulid.Make()
	limits := []inngest.FnConcurrency{
		{Limit: 1},
		{Limit: 1, Scope: inngest.FnConcurrencyScopeApp, ID: constraintapi.SemaphoreIDApp(uuid.New())},
	}
	e := &executor{}
	md := sv2.Metadata{
		ID: sv2.ID{RunID: run, Tenant: sv2.Tenant{AccountID: eligible}},
	}
	md.Config.Semaphores = evaluateFnConcurrency(t.Context(), uuid.New(), limits, nil)
	require.Equal(t, constraintapi.SemaphoreReleaseManual, md.Config.Semaphores[0].Release)
	require.Equal(t, constraintapi.SemaphoreReleaseAuto, md.Config.Semaphores[1].Release)
	require.Nil(t, e.semaphoreOwnerForRun(t.Context(), md))

	e.durableSemaphoreOwnership = func(_ context.Context, account uuid.UUID) bool { return account == eligible }
	expected := constraintapi.RunSemaphoreOwner(run)
	require.Equal(t, &expected, e.semaphoreOwnerForRun(t.Context(), md))
	require.Equal(t, constraintapi.SemaphoreReleaseManual, md.Config.Semaphores[0].Release)
	nonEnrolled := md
	nonEnrolled.ID.Tenant.AccountID = other
	require.Nil(t, e.semaphoreOwnerForRun(t.Context(), nonEnrolled))
	md.Config.Semaphores = md.Config.Semaphores[1:]
	require.Nil(t, e.semaphoreOwnerForRun(t.Context(), md), "auto-release worker capacity has no run owner")
}
