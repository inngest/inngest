package devserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/config"
	"github.com/inngest/inngest/pkg/execution/pauses"
	"github.com/inngest/inngest/pkg/execution/state"
	execstatestore "github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func newTestRunStateApp(
	t *testing.T,
	opts StartOpts,
	options ...fx.Option,
) (*fx.App, sv2.RunService, pauses.Manager) {
	t.Helper()

	var (
		runSvc   sv2.RunService
		pauseMgr pauses.Manager
	)

	app := fx.New(
		fx.NopLogger,
		fx.Supply(opts),
		fx.Provide(
			func() context.Context { return t.Context() },
			func() logger.Logger { return logger.VoidLogger() },
			newRedisClients,
			newRedisState,
		),
		fx.Populate(&runSvc, &pauseMgr),
		fx.Options(options...),
	)
	require.NoError(t, app.Err())

	startCtx, cancelStart := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelStart()
	require.NoError(t, app.Start(startCtx))

	return app, runSvc, pauseMgr
}

func testCreateState(runID ulid.ULID) sv2.CreateState {
	now := time.Now().UTC().Truncate(time.Millisecond)
	evt := json.RawMessage(`{"name":"test/event","data":{"hello":"world"}}`)
	return sv2.CreateState{
		Metadata: sv2.Metadata{
			ID: sv2.ID{
				RunID:      runID,
				FunctionID: uuid.New(),
				Tenant: sv2.Tenant{
					AppID:     uuid.New(),
					EnvID:     uuid.New(),
					AccountID: uuid.New(),
				},
			},
			Config: *sv2.InitConfig(&sv2.Config{
				FunctionVersion: 1,
				ScheduledAt:     now,
				StartedAt:       now,
				EventIDs:        []ulid.ULID{ulid.Make()},
			}),
		},
		Events: []json.RawMessage{evt},
	}
}

func TestNewRedisStateDefaultUsesRedisRunService(t *testing.T) {
	app, runSvc, _ := newTestRunStateApp(t, StartOpts{})
	defer func() {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelStop()
		require.NoError(t, app.Stop(stopCtx))
	}()

	_, isStatestore := runSvc.(*execstatestore.Service)
	require.False(t, isStatestore, "default RunService should remain Redis-backed when UseStatestore is false")

	ctx := t.Context()
	cs := testCreateState(ulid.Make())
	id := cs.Metadata.ID

	_, err := runSvc.Create(ctx, cs)
	require.NoError(t, err)

	stepPayload := []byte(`{"data":"step-one"}`)
	_, err = runSvc.SaveStep(ctx, id, "step-1", stepPayload)
	require.NoError(t, err)

	st, err := runSvc.LoadState(ctx, id)
	require.NoError(t, err)
	require.JSONEq(t, string(stepPayload), string(st.Steps["step-1"]))

	require.NoError(t, runSvc.Delete(ctx, id))
	exists, err := runSvc.Exists(ctx, id)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestNewRedisStateEmbeddedStatestoreInMemory(t *testing.T) {
	app, runSvc, pauseMgr := newTestRunStateApp(t, StartOpts{
		UseStatestore: true,
	})

	svc, isStatestore := runSvc.(*execstatestore.Service)
	require.True(t, isStatestore, "UseStatestore=true should wire *execstatestore.Service as sv2.RunService")
	client := svc.Client()
	require.NotNil(t, client)

	ctx := t.Context()
	cs := testCreateState(ulid.Make())
	cs.Metadata.Config.Idempotency = "dev-idem-mem"
	id := cs.Metadata.ID

	// Create
	created, err := runSvc.Create(ctx, cs)
	require.NoError(t, err)
	require.Equal(t, id, created.Metadata.ID)

	// Explicit idempotency key dedup across distinct RunIDs via IdemShard.
	dupCS := testCreateState(ulid.Make())
	dupCS.Metadata.ID.Tenant = id.Tenant
	dupCS.Metadata.ID.FunctionID = id.FunctionID
	dupCS.Metadata.Config.Idempotency = "dev-idem-mem"
	dupState, err := runSvc.Create(ctx, dupCS)
	require.ErrorIs(t, err, state.ErrIdentifierExists)
	require.Equal(t, id.RunID, dupState.Metadata.ID.RunID)

	// SaveStep
	stepPayload := []byte(`{"data":"embedded-step"}`)
	_, err = runSvc.SaveStep(ctx, id, "step-1", stepPayload)
	require.NoError(t, err)

	// LoadState
	loaded, err := runSvc.LoadState(ctx, id)
	require.NoError(t, err)
	require.Equal(t, id, loaded.Metadata.ID)
	require.Len(t, loaded.Events, 1)
	require.JSONEq(t, string(cs.Events[0]), string(loaded.Events[0]))
	require.JSONEq(t, string(stepPayload), string(loaded.Steps["step-1"]))

	// Verify pause deletion is preserved on Delete.
	eventName := "test/resume"
	pauseID := uuid.New()
	pause := &state.Pause{
		ID:          pauseID,
		WorkspaceID: id.Tenant.EnvID,
		Identifier: state.PauseIdentifier{
			RunID:      id.RunID,
			FunctionID: id.FunctionID,
			AccountID:  id.Tenant.AccountID,
		},
		Event:   &eventName,
		Expires: state.Time(time.Now().Add(time.Minute)),
	}
	idx := pauses.Index{WorkspaceID: id.Tenant.EnvID, EventName: eventName}
	_, err = pauseMgr.Write(ctx, idx, pause)
	require.NoError(t, err)

	gotPause, err := pauseMgr.PauseByID(ctx, idx, pauseID)
	require.NoError(t, err)
	require.NotNil(t, gotPause)

	// Delete must remove both the run state and its associated pauses.
	require.NoError(t, runSvc.Delete(ctx, id))

	exists, err := runSvc.Exists(ctx, id)
	require.NoError(t, err)
	require.False(t, exists)

	_, err = pauseMgr.PauseByID(ctx, idx, pauseID)
	require.Error(t, err, "pause associated with deleted run should be removed by pause deleter")

	// Post-delete idempotency tombstone must propagate to the embedded IdemShard.
	require.Eventually(t, func() bool {
		ent, lErr := runSvc.LookupIdempotency(ctx, id, "dev-idem-mem")
		return lErr == nil && ent != nil && ent.IsTombstone && ent.RunID == id.RunID
	}, 5*time.Second, 10*time.Millisecond, "expected idempotency tombstone after Delete")

	tombCS := testCreateState(ulid.Make())
	tombCS.Metadata.ID.Tenant = id.Tenant
	tombCS.Metadata.ID.FunctionID = id.FunctionID
	tombCS.Metadata.Config.Idempotency = "dev-idem-mem"
	_, err = runSvc.Create(ctx, tombCS)
	require.ErrorIs(t, err, state.ErrIdentifierTombstone)

	// Clean shutdown via Fx OnStop closes the embedded cluster.
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStop()
	require.NoError(t, app.Stop(stopCtx))

	_, err = client.RecordExists(ctx, id.RunID)
	require.True(t, errors.Is(err, cluster.ErrPeerUnavailable), "expected cluster to be closed after app.Stop, got %v", err)
}

func TestNewRedisStateEmbeddedStatestoreWithDir(t *testing.T) {
	dir := t.TempDir()
	cs := testCreateState(ulid.Make())
	cs.Metadata.Config.Idempotency = "dev-idem-persist-live"
	id := cs.Metadata.ID
	stepPayload := []byte(`{"data":"persisted-step"}`)

	delCS := testCreateState(ulid.Make())
	delCS.Metadata.ID.Tenant = id.Tenant
	delCS.Metadata.ID.FunctionID = id.FunctionID
	delCS.Metadata.Config.Idempotency = "dev-idem-persist-del"
	delID := delCS.Metadata.ID

	// First lifecycle: create live + deleted runs and save a step, then stop cleanly.
	app1, runSvc1, _ := newTestRunStateApp(t, StartOpts{
		UseStatestore: true,
		StatestoreDir: dir,
	})
	svc1, ok := runSvc1.(*execstatestore.Service)
	require.True(t, ok)

	ctx := t.Context()
	_, err := runSvc1.Create(ctx, cs)
	require.NoError(t, err)
	_, err = runSvc1.SaveStep(ctx, id, "step-persist", stepPayload)
	require.NoError(t, err)
	_, err = runSvc1.Create(ctx, delCS)
	require.NoError(t, err)
	require.NoError(t, runSvc1.Delete(ctx, delID))
	require.Eventually(t, func() bool {
		ent, lErr := runSvc1.LookupIdempotency(ctx, delID, "dev-idem-persist-del")
		return lErr == nil && ent != nil && ent.IsTombstone && ent.RunID == delID.RunID
	}, 5*time.Second, 10*time.Millisecond, "expected idempotency tombstone before restart")

	stopCtx1, cancelStop1 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStop1()
	require.NoError(t, app1.Stop(stopCtx1))

	_, err = svc1.Client().RecordExists(ctx, id.RunID)
	require.True(t, errors.Is(err, cluster.ErrPeerUnavailable))

	// Second lifecycle against the same StatestoreDir recovers persisted run and idem state.
	app2, runSvc2, _ := newTestRunStateApp(t, StartOpts{
		UseStatestore: true,
		StatestoreDir: dir,
	})
	defer func() {
		stopCtx2, cancelStop2 := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelStop2()
		require.NoError(t, app2.Stop(stopCtx2))
	}()

	loaded, err := runSvc2.LoadState(ctx, id)
	require.NoError(t, err)
	require.Equal(t, id, loaded.Metadata.ID)
	require.JSONEq(t, string(stepPayload), string(loaded.Steps["step-persist"]))

	// Live explicit idempotency key and deleted tombstone must both persist across restart.
	dupLive := testCreateState(ulid.Make())
	dupLive.Metadata.ID.Tenant = id.Tenant
	dupLive.Metadata.ID.FunctionID = id.FunctionID
	dupLive.Metadata.Config.Idempotency = "dev-idem-persist-live"
	_, err = runSvc2.Create(ctx, dupLive)
	require.ErrorIs(t, err, state.ErrIdentifierExists)

	dupDel := testCreateState(ulid.Make())
	dupDel.Metadata.ID.Tenant = id.Tenant
	dupDel.Metadata.ID.FunctionID = id.FunctionID
	dupDel.Metadata.Config.Idempotency = "dev-idem-persist-del"
	_, err = runSvc2.Create(ctx, dupDel)
	require.ErrorIs(t, err, state.ErrIdentifierTombstone)

	require.NoError(t, runSvc2.Delete(ctx, id))
	exists, err := runSvc2.Exists(ctx, id)
	require.NoError(t, err)
	require.False(t, exists)
}

func TestOptionsGraphWithStatestore(t *testing.T) {
	conf, err := config.Dev(t.Context())
	require.NoError(t, err)

	opts := StartOpts{
		Config:        *conf,
		UseStatestore: true,
	}
	require.NoError(t, fx.ValidateApp(options(t.Context(), opts, experiments{})))
}

func TestNewEmbeddedStatestoreDoesNotStartDuringFxProvide(t *testing.T) {
	dir := t.TempDir()
	var runSvc sv2.RunService
	app := fx.New(
		fx.NopLogger,
		fx.Supply(StartOpts{
			UseStatestore: true,
			StatestoreDir: dir,
		}),
		fx.Provide(
			func() context.Context { return t.Context() },
			func() logger.Logger { return logger.VoidLogger() },
			newRedisClients,
			newRedisState,
		),
		fx.Populate(&runSvc),
	)
	require.NoError(t, app.Err())
	require.NotNil(t, runSvc)

	// Before app.Start runs OnStart hooks, StatestoreDir must remain untouched
	// (no WAL directory, no wal.lock, no background node started during Provide).
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries, "embedded statestore must not open disk storage during Fx Provide")

	startCtx, cancelStart := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelStart()
	require.NoError(t, app.Start(startCtx))
	defer func() {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelStop()
		require.NoError(t, app.Stop(stopCtx))
	}()

	entriesAfterStart, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.NotEmpty(t, entriesAfterStart, "embedded statestore should initialize storage during Fx OnStart")

	cs := testCreateState(ulid.Make())
	_, err = runSvc.Create(t.Context(), cs)
	require.NoError(t, err)
}
