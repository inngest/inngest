package devserver

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api/apiv1"
	apiv2 "github.com/inngest/inngest/pkg/api/v2"
	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
	"github.com/inngest/inngest/pkg/cqrs"
	cqrsmanager "github.com/inngest/inngest/pkg/cqrs/manager"
	dbpkg "github.com/inngest/inngest/pkg/db"
	dbsqlite "github.com/inngest/inngest/pkg/db/sqlite"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestRunStatusEndpointsDuringSleepAndAfterCompletion(t *testing.T) {
	db, err := dbsqlite.Open(t.Context(), dbsqlite.Options{ForTest: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	adapter := dbsqlite.New(db)
	store := cqrsmanager.New(adapter)
	runID := ulid.MustParse("01HQ4T3Z8B0000000000000000")
	eventID := ulid.MustParse("01HQ4T3Z8A0000000000000000")
	fnID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	appID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	started := time.Date(2026, 3, 17, 12, 0, 0, 0, time.UTC)
	ended := started.Add(time.Minute)
	_, err = store.UpsertApp(t.Context(), cqrs.UpsertAppParams{ID: appID, Name: "status-app", Url: "http://localhost:3000", Checksum: "status-app"})
	require.NoError(t, err)
	_, err = store.UpsertFunction(t.Context(), cqrs.UpsertFunctionParams{
		ID: fnID, AppID: appID, AccountID: consts.DevServerAccountID, EnvID: consts.DevServerEnvID,
		Name: "Status function", Slug: "status-function", CreatedAt: started,
		Config: `{"name":"Status function","slug":"status-function","triggers":[{"event":"test/status"}]}`,
	})
	require.NoError(t, err)
	require.NoError(t, store.InsertFunctionRun(t.Context(), cqrs.FunctionRun{
		RunID: runID, EventID: eventID, FunctionID: fnID, WorkspaceID: consts.DevServerEnvID, RunStartedAt: started,
	}))

	insertSpan := func(id, dynamicID, parentID, name string, at time.Time, attrs map[string]any) {
		t.Helper()
		encoded, err := json.Marshal(attrs)
		require.NoError(t, err)
		require.NoError(t, adapter.Q().InsertSpan(t.Context(), dbpkg.InsertSpanParams{
			SpanID: id, DynamicSpanID: sql.NullString{String: dynamicID, Valid: true},
			ParentSpanID: sql.NullString{String: parentID, Valid: parentID != ""},
			TraceID:      "trace-status", RunID: runID.String(), Name: name, StartTime: at, EndTime: at,
			AccountID: consts.DevServerAccountID.String(), EnvID: consts.DevServerEnvID.String(),
			AppID: appID.String(), FunctionID: fnID.String(), Attributes: encoded,
		}))
	}
	insertSpan("root-start", "root", "", meta.SpanNameRun, started, map[string]any{
		meta.Attrs.DynamicStatus.Key(): enums.StepStatusRunning.String(),
		meta.Attrs.FunctionID.Key():    fnID.String(),
		meta.Attrs.EventIDs.Key():      []string{eventID.String()},
		meta.Attrs.QueuedAt.Key():      started.UnixMilli(),
		meta.Attrs.StartedAt.Key():     started.UnixMilli(),
	})
	insertSpan("step-done", "done", "root", meta.SpanNameStep, started.Add(time.Second), map[string]any{
		meta.Attrs.DynamicStatus.Key(): enums.StepStatusCompleted.String(),
		meta.Attrs.StepOp.Key():        enums.OpcodeStepRun.String(),
		meta.Attrs.StepName.Key():      "before", meta.Attrs.StepID.Key(): "before",
		meta.Attrs.StartedAt.Key(): started.Add(time.Second).UnixMilli(),
		meta.Attrs.EndedAt.Key():   started.Add(2 * time.Second).UnixMilli(),
	})
	insertSpan("sleep-start", "sleep", "root", meta.SpanNameStep, started.Add(3*time.Second), map[string]any{
		meta.Attrs.DynamicStatus.Key(): enums.StepStatusWaiting.String(),
		meta.Attrs.StepOp.Key():        enums.OpcodeSleep.String(),
		meta.Attrs.StepName.Key():      "nap", meta.Attrs.StepID.Key(): "nap",
		meta.Attrs.StartedAt.Key(): started.Add(3 * time.Second).UnixMilli(),
	})

	v1 := chi.NewRouter()
	v1.Mount("/v1", apiv1.AddRoutes(chi.NewRouter(), apiv1.Opts{TraceReader: store}))
	v2, err := apiv2.NewHTTPHandler(t.Context(), apiv2.ServiceOptions{
		Runs: NewRunProvider(store, nil), Functions: NewFunctionProvider(store, nil, nil),
		FunctionTraces: NewFunctionTraceReader(store),
	}, apiv2.HTTPHandlerOptions{}, apiv2base.NewBase())
	require.NoError(t, err)

	for _, phase := range []struct {
		name        string
		runStatus   enums.RunStatus
		v2RunStatus models.FunctionRunStatus
		traceStatus models.RunTraceSpanStatus
		sleepStatus models.RunTraceSpanStatus
	}{
		{"mid-sleep", enums.RunStatusRunning, models.FunctionRunStatusRunning, models.RunTraceSpanStatusRunning, models.RunTraceSpanStatusWaiting},
		{"completed", enums.RunStatusCompleted, models.FunctionRunStatusCompleted, models.RunTraceSpanStatusCompleted, models.RunTraceSpanStatusCompleted},
	} {
		if phase.runStatus == enums.RunStatusCompleted {
			for _, span := range []struct{ id, parent string }{{"root", ""}, {"sleep", "root"}} {
				insertSpan(span.id+"-end", span.id, span.parent, meta.SpanNameDynamicExtension, ended, map[string]any{
					meta.Attrs.DynamicStatus.Key(): enums.StepStatusCompleted.String(),
					meta.Attrs.EndedAt.Key():       ended.UnixMilli(),
				})
			}
		}
		t.Run(phase.name, func(t *testing.T) {
			t.Run("v1-event-runs", func(t *testing.T) {
				rec := httptest.NewRecorder()
				v1.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/events/"+eventID.String()+"/runs", nil))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var response apiv1.Response[[]cqrs.FunctionRun]
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
				require.Len(t, response.Data, 1)
				require.Equal(t, runID, response.Data[0].RunID)
				require.Equal(t, phase.runStatus, response.Data[0].Status)
			})
			t.Run("v2-get-run", func(t *testing.T) {
				rec := httptest.NewRecorder()
				v2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/runs/"+runID.String(), nil))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var response struct {
					Data struct {
						ID      string
						Status  models.FunctionRunStatus
						EndedAt *time.Time
					}
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
				require.Equal(t, runID.String(), response.Data.ID)
				require.Equal(t, phase.v2RunStatus, response.Data.Status)
				if phase.runStatus == enums.RunStatusCompleted {
					require.NotNil(t, response.Data.EndedAt)
					require.Equal(t, ended, *response.Data.EndedAt)
				} else {
					require.Nil(t, response.Data.EndedAt)
				}
			})
			t.Run("v2-trace", func(t *testing.T) {
				rec := httptest.NewRecorder()
				v2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/runs/"+runID.String()+"/trace", nil))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var response struct {
					Data struct {
						RunID    string
						RootSpan struct {
							Status   models.RunTraceSpanStatus
							Children []struct {
								Name   string
								Status models.RunTraceSpanStatus
							}
						}
					}
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
				require.Equal(t, runID.String(), response.Data.RunID)
				require.Equal(t, phase.traceStatus, response.Data.RootSpan.Status)
				children := map[string]models.RunTraceSpanStatus{}
				for _, child := range response.Data.RootSpan.Children {
					children[child.Name] = child.Status
				}
				require.Equal(t, map[string]models.RunTraceSpanStatus{"before": models.RunTraceSpanStatusCompleted, "nap": phase.sleepStatus}, children)
			})
		})
	}
}
