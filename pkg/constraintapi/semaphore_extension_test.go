package constraintapi

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/stretchr/testify/require"
)

func TestAddLeaseConstraintsPreservesSiblingLease(t *testing.T) {
	ctx := t.Context()
	cm, _, rc, clock := newSemaphoreTestEnv(t)
	accountID, fnID := uuid.New(), uuid.New()
	app := SemaphoreConstraint{ID: SemaphoreIDApp(uuid.New()), Weight: 1}
	sm := NewRedisSemaphoreManager(rc)
	_, err := sm.SetCapacity(ctx, accountID, app.ID, "worker-online", 1)
	require.NoError(t, err)

	refill, err := cm.Acquire(ctx, &CapacityAcquireRequest{
		IdempotencyKey: "refill", LeaseIdempotencyKeys: []string{"first", "sibling"}, Amount: 2,
		AccountID: accountID, EnvID: uuid.New(), FunctionID: fnID,
		Configuration: ConstraintConfig{FunctionVersion: 1, Concurrency: ConcurrencyConfig{FunctionConcurrency: 2}},
		Constraints: []ConstraintItem{{Kind: ConstraintKindConcurrency, Concurrency: &ConcurrencyConstraint{
			Mode: enums.ConcurrencyModeStep, Scope: enums.ConcurrencyScopeFn,
		}}},
		Source:      LeaseSource{Service: ServiceExecutor, Location: CallerLocationBacklogRefill},
		CurrentTime: clock.Now(), Duration: 30 * time.Second, MaximumLifetime: time.Hour,
	})
	require.NoError(t, err)
	require.Len(t, refill.Leases, 2)

	request := &CapacityExtendLeaseRequest{AccountID: accountID, LeaseID: refill.Leases[0].LeaseID, IdempotencyKey: "dispatch", Duration: 30 * time.Second}
	first, exhausted, err := cm.AddLeaseConstraints(ctx, request, []ConstraintItem{{Kind: ConstraintKindSemaphore, Semaphore: &app}})
	require.NoError(t, err)
	require.Empty(t, exhausted)
	require.NotNil(t, first.LeaseID)
	replayed, exhausted, err := cm.AddLeaseConstraints(ctx, request, []ConstraintItem{{Kind: ConstraintKindSemaphore, Semaphore: &app}})
	require.NoError(t, err)
	require.Empty(t, exhausted)
	require.Equal(t, first.LeaseID, replayed.LeaseID)

	_, err = cm.Release(ctx, &CapacityReleaseRequest{AccountID: accountID, LeaseID: refill.Leases[1].LeaseID, IdempotencyKey: "sibling-done"})
	require.NoError(t, err)
	_, used, err := sm.GetCapacity(ctx, accountID, app.ID, "")
	require.NoError(t, err)
	require.EqualValues(t, 1, used, "the sibling lease never acquired the app semaphore")

	_, err = cm.Release(ctx, &CapacityReleaseRequest{AccountID: accountID, LeaseID: *first.LeaseID, IdempotencyKey: "first-done"})
	require.NoError(t, err)
	_, used, err = sm.GetCapacity(ctx, accountID, app.ID, "")
	require.NoError(t, err)
	require.Zero(t, used)
}
