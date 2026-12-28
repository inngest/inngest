package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/inngest"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type functionListerFunc func(context.Context, ListFunctionsOpts) (*ListFunctionsResult, error)

func (f functionListerFunc) ListFunctions(ctx context.Context, opts ListFunctionsOpts) (*ListFunctionsResult, error) {
	return f(ctx, opts)
}

func listFunctionsFixtures() (inngest.DeployedFunction, inngest.DeployedFunction) {
	first := inngest.DeployedFunction{
		ID:      uuid.MustParse("11111111-1111-1111-1111-111111111111"),
		Slug:    "agents-planner",
		AppID:   uuid.MustParse("22222222-2222-2222-2222-222222222222"),
		AppName: "agents",
		Function: inngest.Function{
			Name: "Planner",
			Slug: "planner",
			Metadata: map[string]any{
				"type": "agent",
				"card": map[string]any{"description": "Plans work", "skills": []any{"plan"}},
			},
		},
	}
	second := inngest.DeployedFunction{
		ID:      uuid.MustParse("33333333-3333-3333-3333-333333333333"),
		Slug:    "billing-invoice",
		AppID:   uuid.MustParse("44444444-4444-4444-4444-444444444444"),
		AppName: "billing",
		Function: inngest.Function{
			Name: "Invoice",
			Slug: "invoice",
		},
	}
	return first, second
}

func TestService_ListFunctions(t *testing.T) {
	first, second := listFunctionsFixtures()

	t.Run("maps functions across apps with metadata and page", func(t *testing.T) {
		var got ListFunctionsOpts
		service := NewService(ServiceOptions{FunctionLister: functionListerFunc(func(_ context.Context, opts ListFunctionsOpts) (*ListFunctionsResult, error) {
			got = opts
			return &ListFunctionsResult{Functions: []inngest.DeployedFunction{first, second}}, nil
		})})

		resp, err := service.ListFunctions(t.Context(), &apiv2.ListFunctionsRequest{})

		require.NoError(t, err)
		require.Equal(t, ListFunctionsOpts{Limit: defaultFunctionsLimit}, got)
		require.Len(t, resp.Data, 2)
		require.Equal(t, "planner", resp.Data[0].Id)
		require.Equal(t, "agents", resp.Data[0].App.Id)
		require.Equal(t, "agent", resp.Data[0].Metadata.AsMap()["type"])
		require.Equal(t, "Plans work", resp.Data[0].Metadata.AsMap()["card"].(map[string]any)["description"])
		require.Equal(t, "invoice", resp.Data[1].Id)
		require.Equal(t, "billing", resp.Data[1].App.Id)
		require.Nil(t, resp.Data[1].Metadata)
		require.False(t, resp.Page.HasMore)
		require.Equal(t, int32(defaultFunctionsLimit), resp.Page.Limit)
		require.Nil(t, resp.Page.Cursor)
		require.NotNil(t, resp.Metadata.FetchedAt)
	})

	t.Run("reports paused and archived state", func(t *testing.T) {
		paused, archived := first, second
		paused.PausedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		archived.ArchivedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		service := NewService(ServiceOptions{FunctionLister: functionListerFunc(func(context.Context, ListFunctionsOpts) (*ListFunctionsResult, error) {
			return &ListFunctionsResult{Functions: []inngest.DeployedFunction{paused, archived}}, nil
		})})

		resp, err := service.ListFunctions(t.Context(), &apiv2.ListFunctionsRequest{})

		require.NoError(t, err)
		require.True(t, resp.Data[0].IsPaused)
		require.False(t, resp.Data[0].IsArchived)
		require.False(t, resp.Data[1].IsPaused)
		require.True(t, resp.Data[1].IsArchived)
	})

	t.Run("passes cursor, limit and metadata type and returns next cursor", func(t *testing.T) {
		var got ListFunctionsOpts
		service := NewService(ServiceOptions{FunctionLister: functionListerFunc(func(_ context.Context, opts ListFunctionsOpts) (*ListFunctionsResult, error) {
			got = opts
			return &ListFunctionsResult{Functions: []inngest.DeployedFunction{second}, HasMore: true}, nil
		})})

		resp, err := service.ListFunctions(t.Context(), &apiv2.ListFunctionsRequest{
			Cursor:       new(first.ID.String()),
			Limit:        new(int32(1)),
			MetadataType: new("agent"),
		})

		require.NoError(t, err)
		require.Equal(t, ListFunctionsOpts{Cursor: first.ID, Limit: 1, MetadataType: "agent"}, got)
		require.True(t, resp.Page.HasMore)
		require.Equal(t, second.ID.String(), resp.Page.GetCursor())
	})

	t.Run("passes archived through and defaults to active", func(t *testing.T) {
		var got []ListFunctionsOpts
		service := NewService(ServiceOptions{FunctionLister: functionListerFunc(func(_ context.Context, opts ListFunctionsOpts) (*ListFunctionsResult, error) {
			got = append(got, opts)
			return &ListFunctionsResult{}, nil
		})})

		for _, req := range []*apiv2.ListFunctionsRequest{
			{},
			{Archived: new(false)},
			{Archived: new(true), MetadataType: new("agent"), Limit: new(int32(5))},
		} {
			_, err := service.ListFunctions(t.Context(), req)
			require.NoError(t, err)
		}

		require.Equal(t, []ListFunctionsOpts{
			{Limit: defaultFunctionsLimit},
			{Limit: defaultFunctionsLimit},
			{Limit: 5, MetadataType: "agent", Archived: true},
		}, got)
	})

	t.Run("returns an empty list when the provider returns nil", func(t *testing.T) {
		service := NewService(ServiceOptions{FunctionLister: functionListerFunc(func(context.Context, ListFunctionsOpts) (*ListFunctionsResult, error) {
			return nil, nil
		})})

		resp, err := service.ListFunctions(t.Context(), &apiv2.ListFunctionsRequest{})

		require.NoError(t, err)
		require.NotNil(t, resp.Data)
		require.Empty(t, resp.Data)
		require.False(t, resp.Page.HasMore)
	})

	for _, tc := range []struct {
		name    string
		req     *apiv2.ListFunctionsRequest
		message string
	}{
		{"invalid cursor", &apiv2.ListFunctionsRequest{Cursor: new("not-a-uuid")}, "Cursor is invalid"},
		{"limit too small", &apiv2.ListFunctionsRequest{Limit: new(int32(-1))}, "Limit must be at least 1"},
		{"limit too large", &apiv2.ListFunctionsRequest{Limit: new(int32(maxFunctionsLimit + 1))}, "Limit cannot exceed"},
		{"metadata type too long", &apiv2.ListFunctionsRequest{MetadataType: new(string(make([]byte, 257)))}, "at most 256 bytes"},
		{"metadata type control character", &apiv2.ListFunctionsRequest{MetadataType: new("agent\n")}, "control characters"},
	} {
		t.Run("validates "+tc.name, func(t *testing.T) {
			called := false
			service := NewService(ServiceOptions{FunctionLister: functionListerFunc(func(context.Context, ListFunctionsOpts) (*ListFunctionsResult, error) {
				called = true
				return nil, nil
			})})

			resp, err := service.ListFunctions(t.Context(), tc.req)

			require.Nil(t, resp)
			requireAPIError(t, err, http.StatusBadRequest, "invalid_field_format")
			require.ErrorContains(t, err, tc.message)
			require.False(t, called)
		})
	}

	t.Run("returns not implemented without a lister", func(t *testing.T) {
		service := NewService(ServiceOptions{Functions: &mockFunctionProvider{}})

		resp, err := service.ListFunctions(t.Context(), &apiv2.ListFunctionsRequest{})

		require.Nil(t, resp)
		requireAPIError(t, err, http.StatusNotImplemented, "not_implemented")
	})

	t.Run("hides provider errors", func(t *testing.T) {
		service := NewService(ServiceOptions{FunctionLister: functionListerFunc(func(context.Context, ListFunctionsOpts) (*ListFunctionsResult, error) {
			return nil, errors.New("private database detail")
		})})

		resp, err := service.ListFunctions(t.Context(), &apiv2.ListFunctionsRequest{})

		require.Nil(t, resp)
		requireAPIError(t, err, http.StatusInternalServerError, "internal_error")
		require.NotContains(t, err.Error(), "private database detail")
	})

	t.Run("rate limits before reading", func(t *testing.T) {
		called := false
		limiter := &testEventRateLimiter{limited: true}
		service := NewService(ServiceOptions{
			RateLimitProvider: limiter,
			FunctionLister: functionListerFunc(func(context.Context, ListFunctionsOpts) (*ListFunctionsResult, error) {
				called = true
				return nil, nil
			}),
		})

		resp, err := service.ListFunctions(t.Context(), &apiv2.ListFunctionsRequest{})

		require.Nil(t, resp)
		requireAPIError(t, err, http.StatusTooManyRequests, "rate_limited")
		require.Equal(t, apiv2.V2_ListFunctions_FullMethodName, limiter.method)
		require.False(t, called)
	})
}

func TestHTTPGateway_ListFunctions(t *testing.T) {
	first, second := listFunctionsFixtures()
	first.Function.Metadata["status"] = "FUNCTION_RUN_STATUS_FAILED"

	var got ListFunctionsOpts
	handler, err := newTestHTTPHandler(t.Context(), ServiceOptions{
		FunctionLister: functionListerFunc(func(_ context.Context, opts ListFunctionsOpts) (*ListFunctionsResult, error) {
			got = opts
			return &ListFunctionsResult{Functions: []inngest.DeployedFunction{first, second}, HasMore: true}, nil
		}),
	}, HTTPHandlerOptions{})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/api/v2/functions?limit=2&metadataType=agent&cursor="+uuid.Nil.String(), nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, ListFunctionsOpts{Limit: 2, MetadataType: "agent"}, got)

	var body struct {
		Data []struct {
			ID       string              `json:"id"`
			App      struct{ ID string } `json:"app"`
			Metadata map[string]any      `json:"metadata"`
		} `json:"data"`
		Page struct {
			HasMore bool   `json:"hasMore"`
			Cursor  string `json:"cursor"`
			Limit   int    `json:"limit"`
		} `json:"page"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Data, 2)
	require.Equal(t, "planner", body.Data[0].ID)
	require.Equal(t, "agents", body.Data[0].App.ID)
	require.Equal(t, "agent", body.Data[0].Metadata["type"])
	// metadata is user data and must not be rewritten like enum names
	require.Equal(t, "FUNCTION_RUN_STATUS_FAILED", body.Data[0].Metadata["status"])
	require.Equal(t, "billing", body.Data[1].App.ID)
	require.Nil(t, body.Data[1].Metadata)
	require.True(t, body.Page.HasMore)
	require.Equal(t, second.ID.String(), body.Page.Cursor)
	require.Equal(t, 2, body.Page.Limit)

	t.Run("rejects an invalid cursor", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/functions?cursor=nope", nil))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `"code":"invalid_field_format"`)
	})

	t.Run("rejects unknown query parameters", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/functions?type=agent", nil))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})
}

func TestService_GetFunctions_IncludesMetadata(t *testing.T) {
	first, _ := listFunctionsFixtures()
	functions := &mockFunctionProvider{}
	functions.On("GetFunctions", mock.Anything, "agents", GetFunctionsOpts{Limit: defaultFunctionsLimit}).
		Return(&GetFunctionsResult{Functions: []inngest.DeployedFunction{first}}, nil).Once()
	t.Cleanup(func() { functions.AssertExpectations(t) })

	resp, err := NewService(ServiceOptions{Functions: functions}).GetFunctions(t.Context(), &apiv2.GetFunctionsRequest{AppId: "agents"})

	require.NoError(t, err)
	require.Equal(t, "agent", resp.Data[0].Metadata.AsMap()["type"])
}
