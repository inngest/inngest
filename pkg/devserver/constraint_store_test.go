package devserver

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func TestInMemoryConstraintStoreEnvFlag(t *testing.T) {
	tests := []struct {
		name string
		val  string
		set  bool
		want bool
	}{
		{name: "unset defaults to false", set: false, want: false},
		{name: "empty defaults to false", set: true, val: "", want: false},
		{name: "false", set: true, val: "false", want: false},
		{name: "zero", set: true, val: "0", want: false},
		{name: "invalid", set: true, val: "yes", want: false},
		{name: "true", set: true, val: "true", want: true},
		{name: "one", set: true, val: "1", want: true},
		{name: "uppercase TRUE", set: true, val: "TRUE", want: true},
		{name: "trimmed true", set: true, val: " true ", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(EnvInMemoryConstraintStore, tt.val)
			} else {
				t.Setenv(EnvInMemoryConstraintStore, "")
			}
			exp := readExperiments()
			require.Equal(t, tt.want, exp.inMemoryConstraintStore)
		})
	}
}

func TestInMemoryConstraintStoreNeedsADevServerWithoutPersist(t *testing.T) {
	tests := []struct {
		name     string
		enabled  bool
		persist  bool
		redisURI string
		wantErr  bool
	}{
		{
			name:    "off with persist",
			enabled: false,
			persist: true,
		},
		{
			name:    "on without persist",
			enabled: true,
		},
		{
			name:    "on with persist",
			enabled: true,
			persist: true,
			wantErr: true,
		},
		{
			name:     "on with external redis",
			enabled:  true,
			redisURI: "redis://localhost:6379",
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateInMemoryConstraintStore(tt.enabled, tt.persist, tt.redisURI)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, EnvInMemoryConstraintStore)
			require.ErrorContains(t, err, "--persist")
		})
	}
}

// inngest start sets Persist, so New must fail before it builds anything.
func TestNewRefusesInMemoryConstraintStoreWithPersist(t *testing.T) {
	t.Setenv(EnvInMemoryConstraintStore, "true")
	err := New(context.Background(), StartOpts{
		Persist: true,
	})
	require.ErrorContains(t, err, EnvInMemoryConstraintStore)
}

func TestNewConstraintAPIDefaultRedis(t *testing.T) {
	var (
		capMgr    constraintapi.CapacityManager
		semMgr    constraintapi.SemaphoreManager
		scavenger constraintapi.CapacityLeaseScavenger
	)

	app := fx.New(
		fx.NopLogger,
		fx.Supply(
			StartOpts{},
			experiments{inMemoryConstraintStore: false},
		),
		fx.Provide(
			func() context.Context { return t.Context() },
			func() logger.Logger { return logger.VoidLogger() },
			// the store of Redis snapshots, which StartOpts leaves off.
			func() cqrs.Manager { return nil },
			newRedisClients,
			newConstraintAPI,
		),
		fx.Populate(&capMgr, &semMgr, &scavenger),
	)
	require.NoError(t, app.Err())

	startCtx, cancelStart := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelStart()
	require.NoError(t, app.Start(startCtx))
	defer func() {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelStop()
		require.NoError(t, app.Stop(stopCtx))
	}()

	_, isClusterClient := capMgr.(*cluster.Client)
	require.False(t, isClusterClient, "default backend should be Redis, not cluster.Client")
	require.NotNil(t, semMgr)
	require.NotNil(t, scavenger)
}

func TestNewConstraintAPIInMemoryEndToEnd(t *testing.T) {
	var (
		capMgr    constraintapi.CapacityManager
		semMgr    constraintapi.SemaphoreManager
		scavenger constraintapi.CapacityLeaseScavenger
	)

	app := fx.New(
		fx.NopLogger,
		fx.Supply(
			experiments{inMemoryConstraintStore: true},
		),
		fx.Provide(
			func() context.Context { return t.Context() },
			func() logger.Logger { return logger.VoidLogger() },
			func() *redisClients { return nil },
			newConstraintAPI,
		),
		fx.Populate(&capMgr, &semMgr, &scavenger),
	)
	require.NoError(t, app.Err())

	startCtx, cancelStart := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelStart()
	require.NoError(t, app.Start(startCtx))

	_, capIsCluster := capMgr.(*cluster.Client)
	_, semIsCluster := semMgr.(*cluster.Client)
	require.True(t, capIsCluster, "in-memory backend should provide *cluster.Client as CapacityManager")
	require.True(t, semIsCluster, "in-memory backend should provide *cluster.Client as SemaphoreManager")
	require.Nil(t, scavenger, "in-memory backend runs its own lease sweeper and needs no Redis scavenger")

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	accountID := uuid.New()
	envID := uuid.New()
	fnID := uuid.New()
	src := constraintapi.LeaseSource{
		Service:           constraintapi.ServiceExecutor,
		Location:          constraintapi.CallerLocationSchedule,
		RunProcessingMode: constraintapi.RunProcessingModeBackground,
	}
	cfg := constraintapi.ConstraintConfig{
		FunctionVersion: 1,
		Concurrency: constraintapi.ConcurrencyConfig{
			AccountConcurrency:  5,
			FunctionConcurrency: 2,
		},
	}
	constraints := []constraintapi.ConstraintItem{
		{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeAccount,
			},
		},
		{
			Kind: constraintapi.ConstraintKindConcurrency,
			Concurrency: &constraintapi.ConcurrencyConstraint{
				Mode:  enums.ConcurrencyModeStep,
				Scope: enums.ConcurrencyScopeFn,
			},
		},
	}

	// Check
	checkResp, userErr, internalErr := capMgr.Check(ctx, &constraintapi.CapacityCheckRequest{
		AccountID:     accountID,
		EnvID:         envID,
		FunctionID:    fnID,
		Configuration: cfg,
		Constraints:   constraints,
	})
	require.NoError(t, userErr)
	require.NoError(t, internalErr)
	require.Equal(t, 2, checkResp.AvailableCapacity)

	// Acquire
	acqResp, internalErr := capMgr.Acquire(ctx, &constraintapi.CapacityAcquireRequest{
		IdempotencyKey:       "acq-1",
		AccountID:            accountID,
		EnvID:                envID,
		FunctionID:           fnID,
		Configuration:        cfg,
		Constraints:          constraints,
		Amount:               1,
		LeaseIdempotencyKeys: []string{"lease-1"},
		LeaseRunIDs:          map[string]ulid.ULID{},
		CurrentTime:          time.Now(),
		Duration:             5 * time.Second,
		MaximumLifetime:      time.Minute,
		Source:               src,
	})
	require.NoError(t, internalErr)
	require.Len(t, acqResp.Leases, 1)
	leaseID := acqResp.Leases[0].LeaseID

	// ExtendLease
	extResp, internalErr := capMgr.ExtendLease(ctx, &constraintapi.CapacityExtendLeaseRequest{
		IdempotencyKey: "ext-1",
		AccountID:      accountID,
		LeaseID:        leaseID,
		Duration:       10 * time.Second,
		Source:         src,
	})
	require.NoError(t, internalErr)
	require.NotNil(t, extResp.LeaseID)
	leaseID = *extResp.LeaseID

	// Release
	_, internalErr = capMgr.Release(ctx, &constraintapi.CapacityReleaseRequest{
		IdempotencyKey: "rel-1",
		AccountID:      accountID,
		LeaseID:        leaseID,
		Source:         src,
	})
	require.NoError(t, internalErr)

	// Semaphores: SetCapacity + GetCapacity
	setRes, err := semMgr.SetCapacity(ctx, accountID, "sem:test", "set-1", 3)
	require.NoError(t, err)
	require.True(t, setRes.Applied)

	capacity, usage, err := semMgr.GetCapacity(ctx, accountID, "sem:test", "")
	require.NoError(t, err)
	require.Equal(t, int64(3), capacity)
	require.Equal(t, int64(0), usage)

	// Clean shutdown with zero error (no 1-node drain error).
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStop()
	require.NoError(t, app.Stop(stopCtx))
}
