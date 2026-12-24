package constraintapi

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestOwnedSemaphoreSurvivesItemScavenging(t *testing.T) {
	for _, extend := range []bool{false, true} {
		name := "fresh_acquire"
		if extend {
			name = "extend_refill_lease"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			cm, redis, rc, clock := newSemaphoreTestEnv(t)
			redis.SetTime(clock.Now())
			sm := NewRedisSemaphoreManager(rc)

			accountID, envID, fnID, appID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			app := SemaphoreConstraint{ID: SemaphoreIDApp(appID), Weight: 1}
			manual := SemaphoreConstraint{ID: SemaphoreIDFn(fnID), Weight: 1, Release: SemaphoreReleaseManual}
			owner := SemaphoreOwner{Type: "run", ID: ulid.Make().String()}
			other := SemaphoreOwner{Type: "run", ID: ulid.Make().String()}
			config := ConstraintConfig{FunctionVersion: 1, Concurrency: ConcurrencyConfig{FunctionConcurrency: 10}, Semaphores: []Semaphore{
				{ID: app.ID, Weight: app.Weight}, {ID: manual.ID, Weight: manual.Weight, Release: manual.Release},
			}}
			concurrency := ConstraintItem{Kind: ConstraintKindConcurrency, Concurrency: &ConcurrencyConstraint{Mode: enums.ConcurrencyModeStep, Scope: enums.ConcurrencyScopeFn}}
			request := func(key string, extra ...ConstraintItem) *CapacityAcquireRequest {
				return &CapacityAcquireRequest{
					AccountID: accountID, EnvID: envID, FunctionID: fnID, AppID: appID,
					Configuration: config, Constraints: append([]ConstraintItem{concurrency}, extra...),
					IdempotencyKey: key, LeaseIdempotencyKeys: []string{key}, Amount: 1,
					Source:      LeaseSource{Service: ServiceExecutor, Location: CallerLocationItemLease},
					CurrentTime: clock.Now(), Duration: 30 * time.Second, MaximumLifetime: time.Hour,
				}
			}
			setCapacity := func(sem SemaphoreConstraint, n int64, key string) {
				t.Helper()
				_, err := sm.SetCapacity(ctx, accountID, sem.ID, key, n)
				require.NoError(t, err)
			}
			checkUsage := func(appUsage, manualUsage int64) {
				t.Helper()
				_, actualApp, err := sm.GetCapacity(ctx, accountID, app.ID, "")
				require.NoError(t, err)
				require.Equal(t, appUsage, actualApp)
				_, actualManual, err := sm.GetCapacity(ctx, accountID, manual.ID, "")
				require.NoError(t, err)
				require.Equal(t, manualUsage, actualManual)
			}
			setCapacity(manual, 1, "function-config")
			addApp := ConstraintItem{Kind: ConstraintKindSemaphore, Semaphore: &app}
			addManual := ConstraintItem{Kind: ConstraintKindSemaphore, Semaphore: &manual}
			if extend {
				req := request("batch")
				req.Amount = 2
				req.LeaseIdempotencyKeys = []string{"first", "sibling"}
				batch, err := cm.Acquire(ctx, req)
				require.NoError(t, err)
				require.Len(t, batch.Leases, 2)
				ext := &CapacityExtendLeaseRequest{AccountID: accountID, LeaseID: batch.Leases[0].LeaseID, IdempotencyKey: "extend", Duration: 30 * time.Second}
				denied, exhausted, err := cm.AddLeaseConstraintsForOwner(ctx, ext, []ConstraintItem{addApp, addManual}, owner)
				require.NoError(t, err)
				require.Nil(t, denied.LeaseID)
				require.Equal(t, []ConstraintItem{addApp}, exhausted)
				checkUsage(0, 0)

				setCapacity(app, 1, "worker-online")
				granted, exhausted, err := cm.AddLeaseConstraintsForOwner(ctx, ext, []ConstraintItem{addApp, addManual}, owner)
				require.NoError(t, err)
				require.NotNil(t, granted.LeaseID)
				require.Empty(t, exhausted)
				replay, _, err := cm.AddLeaseConstraintsForOwner(ctx, ext, []ConstraintItem{addApp, addManual}, owner)
				require.NoError(t, err)
				require.Equal(t, granted.LeaseID, replay.LeaseID)
				_, err = cm.Release(ctx, &CapacityReleaseRequest{AccountID: accountID, LeaseID: batch.Leases[1].LeaseID, IdempotencyKey: "sibling"})
				require.NoError(t, err)
			} else {
				denied, err := cm.AcquireForOwner(ctx, request("start", addApp, addManual), owner)
				require.NoError(t, err)
				require.Empty(t, denied.Leases)
				checkUsage(0, 0)
				setCapacity(app, 1, "worker-online")
				granted, err := cm.AcquireForOwner(ctx, request("start", addApp, addManual), owner)
				require.NoError(t, err)
				require.Len(t, granted.Leases, 1)
			}
			checkUsage(1, 1)

			clock.Advance(31 * time.Second)
			redis.FastForward(31 * time.Second)
			res, err := cm.Scavenge(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, res.ReclaimedLeases)
			checkUsage(0, 1)

			blocked, err := cm.AcquireForOwner(ctx, request("other", addApp, addManual), other)
			require.NoError(t, err)
			require.Empty(t, blocked.Leases)
			retry, err := cm.AcquireForOwner(ctx, request("retry", addApp, addManual), owner)
			require.NoError(t, err)
			require.Len(t, retry.Leases, 1)
			checkUsage(1, 1)

			seen := 0
			_, scanErr := cm.ReconcileSemaphoreOwners(ctx, SemaphoreOwnerCursor{}, func(_ context.Context, record SemaphoreOwnerRecord) (bool, error) {
				require.Equal(t, SemaphoreOwnerRecord{Owner: owner, AccountID: accountID, EnvID: envID, FunctionID: fnID}, record)
				seen++
				return false, nil
			})
			require.NoError(t, scanErr)
			require.Equal(t, 1, seen)
			checkUsage(1, 1)

			// Another executor cannot scan the same page during the lease.
			duplicate, scanErr := cm.ClaimSemaphoreOwnerPage(ctx)
			require.NoError(t, scanErr)
			require.Empty(t, duplicate.Records)
			redis.FastForward(15 * time.Second)
			_, scanErr = cm.ReconcileSemaphoreOwners(ctx, SemaphoreOwnerCursor{}, func(_ context.Context, record SemaphoreOwnerRecord) (bool, error) {
				return record.Owner == owner, nil
			})
			require.NoError(t, scanErr)
			require.NoError(t, cm.CloseSemaphoreOwner(ctx, accountID, owner))
			checkUsage(1, 0)
			_, err = cm.AcquireForOwner(ctx, request("retry", addApp, addManual), owner)
			require.ErrorIs(t, err, ErrSemaphoreOwnerClosed)

			_, err = cm.Release(ctx, &CapacityReleaseRequest{AccountID: accountID, LeaseID: retry.Leases[0].LeaseID, IdempotencyKey: "finished"})
			require.NoError(t, err)
			next, err := cm.AcquireForOwner(ctx, request("other", addApp, addManual), other)
			require.NoError(t, err)
			require.Len(t, next.Leases, 1)
			require.NoError(t, cm.CloseSemaphoreOwner(ctx, accountID, owner))
			checkUsage(1, 1)
		})
	}
}

func TestCloseSemaphoreOwnerBeforeAdmission(t *testing.T) {
	cm, _, _, clock := newSemaphoreTestEnv(t)
	ctx := t.Context()
	accountID := uuid.New()
	owner := SemaphoreOwner{Type: "session", ID: "cancelled-before-start"}
	sem := SemaphoreConstraint{ID: SemaphoreIDFn(uuid.New()), Weight: 1, Release: SemaphoreReleaseManual}
	require.NoError(t, cm.CloseSemaphoreOwner(ctx, accountID, owner))
	_, err := cm.AcquireForOwner(ctx, &CapacityAcquireRequest{
		AccountID: accountID, EnvID: uuid.New(), FunctionID: uuid.New(),
		IdempotencyKey: "late-start", LeaseIdempotencyKeys: []string{"late-start"},
		Source:      LeaseSource{Service: ServiceExecutor, Location: CallerLocationItemLease},
		CurrentTime: clock.Now(), Amount: 1, Duration: time.Minute, MaximumLifetime: time.Hour,
		Constraints:   []ConstraintItem{{Kind: ConstraintKindSemaphore, Semaphore: &sem}},
		Configuration: ConstraintConfig{FunctionVersion: 1, Semaphores: []Semaphore{{ID: sem.ID, Weight: sem.Weight, Release: sem.Release}}},
	}, owner)
	require.ErrorIs(t, err, ErrSemaphoreOwnerClosed)
}

func TestOwnerOnlyLeaseCanRenewAndRelease(t *testing.T) {
	cm, _, rc, clock := newSemaphoreTestEnv(t)
	ctx := t.Context()
	accountID, fnID := uuid.New(), uuid.New()
	owner := RunSemaphoreOwner(ulid.Make())
	sem := SemaphoreConstraint{ID: SemaphoreIDFn(fnID), Weight: 1, Release: SemaphoreReleaseManual}
	sm := NewRedisSemaphoreManager(rc)
	_, err := sm.SetCapacity(ctx, accountID, sem.ID, "limit", 1)
	require.NoError(t, err)
	acquired, ierr := cm.AcquireForOwner(ctx, &CapacityAcquireRequest{
		AccountID: accountID, FunctionID: fnID, EnvID: uuid.New(),
		Amount: 1, IdempotencyKey: "start", LeaseIdempotencyKeys: []string{"start"},
		CurrentTime: clock.Now(), Duration: time.Minute, MaximumLifetime: time.Hour,
		Source:      LeaseSource{Service: ServiceExecutor, Location: CallerLocationItemLease},
		Constraints: []ConstraintItem{{Kind: ConstraintKindSemaphore, Semaphore: &sem}},
		Configuration: ConstraintConfig{FunctionVersion: 1, Semaphores: []Semaphore{
			{ID: sem.ID, Weight: sem.Weight, Release: sem.Release},
		}},
	}, owner)
	require.NoError(t, ierr)
	require.Len(t, acquired.Leases, 1)

	renewed, ierr := cm.ExtendLease(ctx, &CapacityExtendLeaseRequest{
		AccountID: accountID, LeaseID: acquired.Leases[0].LeaseID, IdempotencyKey: "renew", Duration: time.Minute,
	})
	require.NoError(t, ierr)
	require.NotNil(t, renewed.LeaseID)
	_, ierr = cm.Release(ctx, &CapacityReleaseRequest{
		AccountID: accountID, LeaseID: *renewed.LeaseID, IdempotencyKey: "release",
	})
	require.NoError(t, ierr)
	_, used, err := sm.GetCapacity(ctx, accountID, sem.ID, "")
	require.NoError(t, err)
	require.EqualValues(t, 1, used, "the owner keeps its slot after item cleanup")
	require.NoError(t, cm.CloseSemaphoreOwner(ctx, accountID, owner))
	_, used, err = sm.GetCapacity(ctx, accountID, sem.ID, "")
	require.NoError(t, err)
	require.Zero(t, used)
}

func TestRunSemaphoreOwnerFenceExpiresWithoutReopening(t *testing.T) {
	cm, redis, rc, clock := newSemaphoreTestEnv(t)
	ctx := t.Context()
	now := clock.Now()
	redis.SetTime(now)
	account, fn := uuid.New(), uuid.New()
	owner := RunSemaphoreOwner(ulid.MustNew(ulid.Timestamp(now), nil))
	sem := SemaphoreConstraint{ID: SemaphoreIDFn(fn), Weight: 1, Release: SemaphoreReleaseManual}
	sm := NewRedisSemaphoreManager(rc)
	_, err := sm.SetCapacity(ctx, account, sem.ID, "limit", 1)
	require.NoError(t, err)
	req := &CapacityAcquireRequest{
		AccountID: account, EnvID: uuid.New(), FunctionID: fn,
		IdempotencyKey: "first", LeaseIdempotencyKeys: []string{"first"},
		Source:      LeaseSource{Service: ServiceExecutor, Location: CallerLocationItemLease},
		CurrentTime: now, Amount: 1, Duration: time.Minute, MaximumLifetime: time.Hour,
		Constraints:   []ConstraintItem{{Kind: ConstraintKindSemaphore, Semaphore: &sem}},
		Configuration: ConstraintConfig{FunctionVersion: 1, Semaphores: []Semaphore{{ID: sem.ID, Weight: sem.Weight, Release: sem.Release}}},
	}
	_, ierr := cm.AcquireForOwner(ctx, req, owner)
	require.NoError(t, ierr)
	require.NoError(t, cm.CloseSemaphoreOwner(ctx, account, owner))
	key, err := owner.key(account)
	require.NoError(t, err)
	require.Positive(t, redis.TTL(key))
	_, ierr = cm.AcquireForOwner(ctx, req, owner)
	require.ErrorIs(t, ierr, ErrSemaphoreOwnerClosed)

	advance := RunSemaphoreOwnerAdmissionWindow + time.Second
	clock.Advance(advance)
	redis.FastForward(advance)
	redis.SetTime(clock.Now())
	require.False(t, redis.Exists(key))
	req.CurrentTime = clock.Now()
	req.IdempotencyKey = "late"
	req.LeaseIdempotencyKeys = []string{"late"}
	_, ierr = cm.AcquireForOwner(ctx, req, owner)
	require.ErrorIs(t, ierr, ErrSemaphoreOwnerClosed)
	_, used, err := sm.GetCapacity(ctx, account, sem.ID, "")
	require.NoError(t, err)
	require.Zero(t, used)
}
