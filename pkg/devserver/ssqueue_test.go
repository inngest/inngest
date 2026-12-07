package devserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/constraintapi"
	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/execution/state"
	execstatestore "github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func TestNewRefusesConstraintAPIFlagWithPersist(t *testing.T) {
	err := New(context.Background(), StartOpts{
		UseConstraintAPI: true,
		Persist:          true,
	})
	require.ErrorContains(t, err, "--constraintapi")
	require.ErrorContains(t, err, "--persist")
}

func TestAllThreeFlags_ConstraintAPI_Statestore_SSQueue_InMemory(t *testing.T) {
	var (
		dbcqrs    cqrs.Manager
		capMgr    constraintapi.CapacityManager
		scavenger constraintapi.CapacityLeaseScavenger
		runSvc    sv2.RunService
		shard     queue.QueueShard
		q         queueProcessor
	)

	opts := StartOpts{
		UseConstraintAPI: true,
		UseStatestore:    true,
		UseSSQueue:       true,
		QueueWorkers:     4,
		Tick:             50 * time.Millisecond,
	}

	app := fx.New(
		fx.NopLogger,
		fx.Supply(
			opts,
			experiments{inMemoryConstraintStore: true},
		),
		fx.Provide(
			func() context.Context { return t.Context() },
			func() logger.Logger { return logger.VoidLogger() },
			newDatabase,
			newCQRS,
			newRedisClients,
			newRedisState,
			newConstraintAPI,
			newQueue,
		),
		fx.Populate(&dbcqrs, &capMgr, &scavenger, &runSvc, &shard, &q),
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

	_, isConstraintCluster := capMgr.(*cluster.Client)
	require.True(t, isConstraintCluster, "--constraintapi should wire *cluster.Client")
	require.Nil(t, scavenger, "in-memory constraint store runs its own sweeper")

	_, isStatestore := runSvc.(*execstatestore.Service)
	require.True(t, isStatestore, "--statestore should wire *execstatestore.Service")

	ssShard, isSSQueue := shard.(*ssqueue.Shard)
	require.True(t, isSSQueue, "--ssqueue should wire *ssqueue.Shard")
	require.NotNil(t, ssShard)

	// Smoke-test end-to-end execution through the wired ssqueue processor.
	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()

	var executed atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = q.Run(runCtx, func(ctx context.Context, info queue.RunInfo, item queue.Item) (queue.RunResult, error) {
			if executed.Add(1) == 1 {
				cancelRun()
			}
			return queue.RunResult{}, nil
		})
	}()

	fnID := uuid.New()
	acctID := uuid.New()
	envID := uuid.New()
	appID := uuid.New()
	fnCfg, err := json.Marshal(inngest.Function{
		ID:              fnID,
		Slug:            "dev-ssqueue-smoke",
		Name:            "dev-ssqueue-smoke",
		FunctionVersion: 1,
	})
	require.NoError(t, err)
	_, err = dbcqrs.UpsertFunction(t.Context(), cqrs.UpsertFunctionParams{
		ID:        fnID,
		AccountID: acctID,
		EnvID:     envID,
		AppID:     appID,
		Name:      "dev-ssqueue-smoke",
		Slug:      "dev-ssqueue-smoke",
		Config:    string(fnCfg),
		CreatedAt: time.Now(),
	})
	require.NoError(t, err)

	jobID := "dev-ssqueue-smoke-1"
	err = q.Enqueue(t.Context(), queue.Item{
		JobID:       &jobID,
		WorkspaceID: envID,
		Kind:        queue.KindStart,
		Identifier: state.Identifier{
			RunID:           ulid.Make(),
			WorkflowID:      fnID,
			WorkflowVersion: 1,
			WorkspaceID:     envID,
			AppID:           appID,
			AccountID:       acctID,
		},
	}, time.Now(), queue.EnqueueOpts{})
	require.NoError(t, err)

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for ssqueue job execution")
	}
	require.Equal(t, int32(1), executed.Load())
}

func TestSSQueueFlagWithStatestoreDir(t *testing.T) {
	dir := t.TempDir()
	var (
		runSvc sv2.RunService
		shard  queue.QueueShard
	)

	opts := StartOpts{
		UseStatestore: true,
		UseSSQueue:    true,
		StatestoreDir: dir,
		QueueWorkers:  2,
		Tick:          50 * time.Millisecond,
	}

	app := fx.New(
		fx.NopLogger,
		fx.Supply(
			opts,
			experiments{},
		),
		fx.Provide(
			func() context.Context { return t.Context() },
			func() logger.Logger { return logger.VoidLogger() },
			newDatabase,
			newCQRS,
			newRedisClients,
			newRedisState,
			newConstraintAPI,
			newQueue,
		),
		fx.Populate(&runSvc, &shard),
	)
	require.NoError(t, app.Err())

	startCtx, cancelStart := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelStart()
	require.NoError(t, app.Start(startCtx))

	_, isStatestore := runSvc.(*execstatestore.Service)
	require.True(t, isStatestore)
	_, isSSQueue := shard.(*ssqueue.Shard)
	require.True(t, isSSQueue)

	entries, err := os.ReadDir(filepath.Join(dir, "queue"))
	require.NoError(t, err)
	require.NotEmpty(t, entries, "disk-backed ssqueue should initialize files under <statestore-dir>/queue")

	stopCtx, cancelStop := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStop()
	require.NoError(t, app.Stop(stopCtx))
}
