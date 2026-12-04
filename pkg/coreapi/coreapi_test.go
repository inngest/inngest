package coreapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/history_reader"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type stubHistoryReader struct {
	history_reader.Reader
}

type stubRunService struct {
	statev2.RunService

	loadMetadata func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error)
	loadEvents   func(ctx context.Context, id statev2.ID) ([]json.RawMessage, error)
	loadSteps    func(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error)
	deleteRun    func(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error
}

func (s *stubRunService) LoadMetadata(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	return s.loadMetadata(ctx, id, opts...)
}

func (s *stubRunService) LoadEvents(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
	return s.loadEvents(ctx, id)
}

func (s *stubRunService) LoadSteps(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	return s.loadSteps(ctx, id)
}

func (s *stubRunService) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	return s.deleteRun(ctx, id, opts...)
}

func newTestCoreAPI(t *testing.T, svc statev2.RunService) *CoreAPI {
	t.Helper()
	disableGQL := true
	core, err := NewCoreApi(Options{
		AuthMiddleware: func(next http.Handler) http.Handler { return next },
		Logger:         logger.VoidLogger(),
		State:          svc,
		HistoryReader:  stubHistoryReader{},
		DisableGraphQL: &disableGQL,
	})
	require.NoError(t, err)
	return core
}

func TestCoreAPIGetEventBatch(t *testing.T) {
	runID := ulid.Make()
	fnID := uuid.New()
	fullID := statev2.ID{
		RunID:      runID,
		FunctionID: fnID,
		Tenant: statev2.Tenant{
			AccountID: consts.DevServerAccountID,
			EnvID:     consts.DevServerEnvID,
			AppID:     uuid.New(),
		},
	}

	t.Run("returns event batch via statev2 RunService", func(t *testing.T) {
		var metaReqID, eventsReqID statev2.ID
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				metaReqID = id
				return statev2.Metadata{ID: fullID}, nil
			},
			loadEvents: func(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
				eventsReqID = id
				return []json.RawMessage{
					json.RawMessage(`{"name":"app/test","data":{"n":1}}`),
					json.RawMessage(`{"name":"app/test","data":{"n":2}}`),
				}, nil
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/batch", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, runID, metaReqID.RunID)
		require.Equal(t, consts.DevServerAccountID, metaReqID.Tenant.AccountID)
		require.Equal(t, fullID, eventsReqID)

		var got []map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Len(t, got, 2)
		require.Equal(t, "app/test", got[0]["name"])
		require.Equal(t, float64(2), got[1]["data"].(map[string]any)["n"])
	})

	t.Run("nil events slice encodes empty JSON array", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{ID: fullID}, nil
			},
			loadEvents: func(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
				return nil, nil
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/batch", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `[]`, rec.Body.String())
	})

	t.Run("invalid run ID returns 400", func(t *testing.T) {
		core := newTestCoreAPI(t, &stubRunService{})
		req := httptest.NewRequest(http.MethodGet, "/runs/not-a-ulid/batch", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("missing run metadata returns 410", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{}, statev2.ErrRunNotFound
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/batch", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusGone, rec.Code)
	})

	t.Run("events load error returns 410", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{ID: fullID}, nil
			},
			loadEvents: func(ctx context.Context, id statev2.ID) ([]json.RawMessage, error) {
				return nil, errors.New("events missing")
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/batch", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusGone, rec.Code)
	})

	t.Run("nil state returns 500", func(t *testing.T) {
		core := newTestCoreAPI(t, nil)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/batch", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

func TestCoreAPIGetActions(t *testing.T) {
	runID := ulid.Make()
	fnID := uuid.New()
	fullID := statev2.ID{
		RunID:      runID,
		FunctionID: fnID,
		Tenant: statev2.Tenant{
			AccountID: consts.DevServerAccountID,
			EnvID:     consts.DevServerEnvID,
			AppID:     uuid.New(),
		},
	}

	t.Run("returns step outputs via statev2 RunService", func(t *testing.T) {
		var stepsReqID statev2.ID
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{ID: fullID}, nil
			},
			loadSteps: func(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
				stepsReqID = id
				return map[string]json.RawMessage{
					"step-1": json.RawMessage(`{"data":"ok"}`),
				}, nil
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/actions", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, fullID, stepsReqID)
		require.JSONEq(t, `{"step-1":{"data":"ok"}}`, rec.Body.String())
	})

	t.Run("nil steps map encodes empty JSON object", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{ID: fullID}, nil
			},
			loadSteps: func(ctx context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
				return nil, nil
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/actions", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `{}`, rec.Body.String())
	})

	t.Run("missing run metadata returns 410", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{}, statev2.ErrRunNotFound
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/actions", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusGone, rec.Code)
	})

	t.Run("nil state returns 500", func(t *testing.T) {
		core := newTestCoreAPI(t, nil)
		req := httptest.NewRequest(http.MethodGet, "/runs/"+runID.String()+"/actions", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
	})
}

func TestCoreAPICancelRun(t *testing.T) {
	runID := ulid.Make()
	fullID := statev2.ID{
		RunID:      runID,
		FunctionID: uuid.New(),
		Tenant: statev2.Tenant{
			AccountID: consts.DevServerAccountID,
			EnvID:     consts.DevServerEnvID,
			AppID:     uuid.New(),
		},
	}

	t.Run("deletes run via statev2 RunService and returns 204", func(t *testing.T) {
		var deletedID statev2.ID
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{ID: fullID}, nil
			},
			deleteRun: func(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
				deletedID = id
				return nil
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodDelete, "/runs/"+runID.String(), nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusNoContent, rec.Code)
		require.Equal(t, fullID, deletedID)
	})

	t.Run("missing run returns 404", func(t *testing.T) {
		svc := &stubRunService{
			loadMetadata: func(ctx context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
				return statev2.Metadata{}, statev2.ErrRunNotFound
			},
		}

		core := newTestCoreAPI(t, svc)
		req := httptest.NewRequest(http.MethodDelete, "/runs/"+runID.String(), nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusNotFound, rec.Code)
	})

	t.Run("invalid run ID returns 400", func(t *testing.T) {
		core := newTestCoreAPI(t, &stubRunService{})
		req := httptest.NewRequest(http.MethodDelete, "/runs/not-a-ulid", nil)
		rec := httptest.NewRecorder()
		core.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
	})
}
