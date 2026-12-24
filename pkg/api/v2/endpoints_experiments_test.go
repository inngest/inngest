package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/inngest/inngest/pkg/consts"
	chdb "github.com/inngest/inngest/pkg/db/clickhouse"
	"github.com/inngest/inngest/pkg/inngest"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newTestClickHouse(t *testing.T) *chdriver.Handle {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	h, err := chdriver.Open(ctx, chdriver.Options{
		Mode:     chdriver.ModeSubprocess,
		Database: "apiv2_exp_test",
		Persist:  false,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer closeCancel()
		_ = h.Close(closeCtx)
	})
	require.NoError(t, chdb.Migrate(ctx, h, chdb.MigrateOptions{}))
	return h
}

// insertExperimentRun inserts a dev server run on app "app" assigned to
// variant of experiment name, w/ a run-scoped score per entry in scores.
func insertExperimentRun(t *testing.T, conn driver.Conn, appID, functionID uuid.UUID, runID, name, variant string, scores map[string]float64, queuedAt time.Time) {
	t.Helper()
	now := queuedAt.UTC()
	ended := now.Add(time.Second)

	runBatch, err := conn.PrepareBatch(t.Context(), `
INSERT INTO runs
  (account_id, env_id, run_id, queued_at, scheduled_at, started_at, ended_at,
   app_id, app_name, function_id, function_slug, triggering_event_name,
   status, inputs, output, error, attributes, event_ids,
   is_deferred, defer_parent_fn_slug, defer_parent_run_ids, trace_id,
   `+"`sessions.key`, `sessions.id`"+`, ingested_at)`)
	require.NoError(t, err)
	defer runBatch.Close()
	require.NoError(t, runBatch.Append(
		consts.DevServerAccountID, consts.DevServerEnvID, runID, now, now, &now, &ended,
		appID, "app", functionID, "app-fn", "test/event",
		"Completed", []string{}, (*string)(nil), (*string)(nil), map[string]string{}, []string{},
		false, "", []string{}, "trace-"+runID,
		[]string{}, []string{}, ended,
	))
	require.NoError(t, runBatch.Send())

	md := func(kind string, values any) {
		b, err := json.Marshal(values)
		require.NoError(t, err)
		batch, err := conn.PrepareBatch(t.Context(), `
INSERT INTO run_metadata
  (account_id, env_id, app_id, app_name, function_id, function_slug, run_id, run_queued_at, span_id, step_id, step_type, scope, kind, is_user, values, created_at)`)
		require.NoError(t, err)
		defer batch.Close()
		require.NoError(t, batch.Append(
			consts.DevServerAccountID, consts.DevServerEnvID, appID, "app", functionID, "app-fn",
			runID, now, runID+"-span", (*string)(nil), (*string)(nil),
			"run", kind, false, string(b), now,
		))
		require.NoError(t, batch.Send())
	}
	md("experiment", map[string]any{"name": name, "variant": variant})
	for k, v := range scores {
		md("score."+k, map[string]any{"value": v, "experiment": name})
	}
}

func experimentsService(t *testing.T, h *chdriver.Handle) (*Service, *mockFunctionProvider, uuid.UUID) {
	appID, functionID := uuid.New(), uuid.New()
	now := time.Now().UTC().Truncate(time.Millisecond)
	insertExperimentRun(t, h.Write, appID, functionID, "r1", "checkout", "a", map[string]float64{"latency": 10}, now.Add(-2*time.Hour))
	insertExperimentRun(t, h.Write, appID, functionID, "r2", "checkout", "b", map[string]float64{"latency": 30}, now.Add(-time.Hour))

	functions := &mockFunctionProvider{}
	functions.On("GetFunctionByApp", mock.Anything, "app", "fn").Return(inngest.DeployedFunction{ID: functionID}, nil)
	functions.On("GetFunctionByApp", mock.Anything, "app", "missing").Return(inngest.DeployedFunction{}, ErrFunctionNotFound)

	return NewService(ServiceOptions{ClickHouse: h, Functions: functions}), functions, functionID
}

func TestExperiments_RequireClickHouse(t *testing.T) {
	service := NewService(ServiceOptions{})

	_, err := service.ListExperiments(context.Background(), &apiv2.ListExperimentsRequest{})
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.ErrorContains(t, err, "Experiments requires dual-write")

	_, err = service.GetExperiment(context.Background(), &apiv2.GetExperimentRequest{AppId: "app", FunctionId: "fn", ExperimentId: "exp"})
	require.Equal(t, codes.Unimplemented, status.Code(err))
	require.ErrorContains(t, err, "Experiments requires dual-write")
}

func TestExperimentsEndpoints(t *testing.T) {
	h := newTestClickHouse(t)
	service, _, _ := experimentsService(t, h)
	ctx := context.Background()

	t.Run("ListExperiments", func(t *testing.T) {
		resp, err := service.ListExperiments(ctx, &apiv2.ListExperimentsRequest{})
		require.NoError(t, err)
		require.False(t, resp.Page.HasMore)
		require.Len(t, resp.Data, 1)
		exp := resp.Data[0]
		require.Equal(t, "checkout", exp.Id)
		require.Equal(t, []string{"a", "b"}, exp.Variants)
		require.EqualValues(t, 2, exp.VariantCount)
		require.EqualValues(t, 2, exp.TotalRuns)
		require.Equal(t, "fn", exp.Function.Id)
		require.Equal(t, "app", exp.Function.App.Id)
		require.Equal(t, "app-fn", exp.Function.GetSlug())

		resp, err = service.ListExperiments(ctx, &apiv2.ListExperimentsRequest{AppId: "app", FunctionId: "fn"})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)

		_, err = service.ListExperiments(ctx, &apiv2.ListExperimentsRequest{AppId: "app"})
		require.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = service.ListExperiments(ctx, &apiv2.ListExperimentsRequest{AppId: "app", FunctionId: "missing"})
		require.Equal(t, codes.NotFound, status.Code(err))

		_, err = service.ListExperiments(ctx, &apiv2.ListExperimentsRequest{Cursor: new("nope")})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("GetExperiment", func(t *testing.T) {
		resp, err := service.GetExperiment(ctx, &apiv2.GetExperimentRequest{AppId: "app", FunctionId: "fn", ExperimentId: "checkout"})
		require.NoError(t, err)
		require.Equal(t, "checkout", resp.Data.Id)
		require.Len(t, resp.Data.Variants, 2)
		require.Equal(t, "a", resp.Data.Variants[0].VariantName)
		require.EqualValues(t, 1, resp.Data.Variants[0].RunCount)
		require.Equal(t, []*apiv2.ExperimentVariantMetric{{Key: "latency", Avg: 10, Min: 10, Max: 10}}, resp.Data.Variants[0].Metrics)
		require.NotNil(t, resp.Data.VariantWeights, "never null")

		resp, err = service.GetExperiment(ctx, &apiv2.GetExperimentRequest{AppId: "app", FunctionId: "fn", ExperimentId: "checkout", Variant: new("b")})
		require.NoError(t, err)
		require.Len(t, resp.Data.Variants, 1)
		require.Equal(t, "b", resp.Data.Variants[0].VariantName)

		_, err = service.GetExperiment(ctx, &apiv2.GetExperimentRequest{AppId: "app", FunctionId: "fn", ExperimentId: "checkout", Variant: new("c")})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "was not found for experiment")

		_, err = service.GetExperiment(ctx, &apiv2.GetExperimentRequest{AppId: "app", FunctionId: "fn", ExperimentId: "nope"})
		require.Equal(t, codes.NotFound, status.Code(err))

		_, err = service.GetExperiment(ctx, &apiv2.GetExperimentRequest{AppId: "app", FunctionId: "missing", ExperimentId: "checkout"})
		require.Equal(t, codes.NotFound, status.Code(err))

		_, err = service.GetExperiment(ctx, &apiv2.GetExperimentRequest{AppId: "app", FunctionId: "fn"})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("HTTPPathDecoding", func(t *testing.T) {
		appID, functionID := uuid.New(), uuid.New()
		now := time.Now().UTC().Truncate(time.Millisecond)
		insertExperimentRun(t, h.Write, appID, functionID, "r3", "20%faster", "a", nil, now.Add(-2*time.Hour))
		insertExperimentRun(t, h.Write, appID, functionID, "r4", "team/checkout", "b", nil, now.Add(-time.Hour))

		functions := &mockFunctionProvider{}
		functions.On("GetFunctionByApp", mock.Anything, "app", "fn2").Return(inngest.DeployedFunction{ID: functionID}, nil)
		handler, err := newTestHTTPHandler(context.Background(), ServiceOptions{ClickHouse: h, Functions: functions}, HTTPHandlerOptions{})
		require.NoError(t, err)

		for path, want := range map[string]string{
			"/v2/apps/app/functions/fn2/experiments/20%25faster":     "20%faster",
			"/v2/apps/app/functions/fn2/experiments/team/checkout":   "team/checkout",
			"/v2/apps/app/functions/fn2/experiments/team%2Fcheckout": "team/checkout",
		} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", path, rec.Body.String())
			var resp struct {
				Data struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			require.Equal(t, want, resp.Data.ID, path)
		}
	})
}
