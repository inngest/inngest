package devserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	apiv2 "github.com/inngest/inngest/pkg/api/v2"
	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/stretchr/testify/require"
)

func seedListFunctions(t *testing.T, ds *devserver) (agentsApp, billingApp, goneApp uuid.UUID) {
	t.Helper()
	agentsApp, billingApp, goneApp = uuid.New(), uuid.New(), uuid.New()
	for id, name := range map[uuid.UUID]string{agentsApp: "agents", billingApp: "billing", goneApp: "gone"} {
		_, err := ds.Data.UpsertApp(t.Context(), cqrs.UpsertAppParams{ID: id, Name: name})
		require.NoError(t, err)
	}
	for _, fn := range []struct {
		id     string
		app    uuid.UUID
		slug   string
		config string
	}{
		{"00000000-0000-0000-0000-000000000001", agentsApp, "agents-planner", `{"name":"Planner","slug":"planner","triggers":[{"event":"agent/planner"}],"metadata":{"type":"agent","card":{"description":"Plans"}}}`},
		{"00000000-0000-0000-0000-000000000002", billingApp, "billing-invoice", `{"name":"Invoice","slug":"invoice","triggers":[{"event":"invoice/created"}]}`},
		{"00000000-0000-0000-0000-000000000003", agentsApp, "agents-writer", `{"name":"Writer","slug":"writer","triggers":[{"event":"agent/writer"}],"metadata":{"type":"agent"}}`},
		{"00000000-0000-0000-0000-000000000004", billingApp, "billing-thread", `{"name":"Thread","slug":"thread","triggers":[{"event":"thread/created"}],"metadata":{"type":"thread"}}`},
		{"00000000-0000-0000-0000-000000000005", agentsApp, "agents-reviewer", `{"name":"Reviewer","slug":"reviewer","triggers":[{"event":"agent/reviewer"}],"metadata":{"type":"agent"}}`},
		{"00000000-0000-0000-0000-000000000006", goneApp, "gone-agent", `{"name":"Gone","slug":"agent","triggers":[{"event":"agent/gone"}],"metadata":{"type":"agent"}}`},
	} {
		_, err := ds.Data.UpsertFunction(t.Context(), cqrs.UpsertFunctionParams{
			ID: uuid.MustParse(fn.id), AppID: fn.app, Slug: fn.slug, Name: fn.slug, Config: fn.config,
		})
		require.NoError(t, err)
	}
	require.NoError(t, ds.Data.DeleteApp(t.Context(), goneApp))
	return agentsApp, billingApp, goneApp
}

func TestFunctionProviderListFunctions(t *testing.T) {
	ds := newTestDevServer(t)
	seedListFunctions(t, ds)
	provider := NewFunctionProvider(ds.Data, nil, nil)

	list := func(t *testing.T, opts apiv2.ListFunctionsOpts) ([]string, bool) {
		t.Helper()
		result, err := provider.ListFunctions(t.Context(), opts)
		require.NoError(t, err)
		var got []string
		for _, fn := range result.Functions {
			got = append(got, fn.AppName+"/"+fn.Function.Slug)
		}
		return got, result.HasMore
	}

	t.Run("lists every app in stable order and skips archived apps", func(t *testing.T) {
		got, hasMore := list(t, apiv2.ListFunctionsOpts{Limit: 20})
		require.Equal(t, []string{"agents/planner", "billing/invoice", "agents/writer", "billing/thread", "agents/reviewer"}, got)
		require.False(t, hasMore)
	})

	t.Run("pages with a cursor", func(t *testing.T) {
		var all []string
		opts := apiv2.ListFunctionsOpts{Limit: 2}
		for pages := 0; ; pages++ {
			require.Less(t, pages, 5)
			result, err := provider.ListFunctions(t.Context(), opts)
			require.NoError(t, err)
			for _, fn := range result.Functions {
				all = append(all, fn.AppName+"/"+fn.Function.Slug)
			}
			if !result.HasMore {
				break
			}
			opts.Cursor = result.Functions[len(result.Functions)-1].ID
		}
		require.Equal(t, []string{"agents/planner", "billing/invoice", "agents/writer", "billing/thread", "agents/reviewer"}, all)
	})

	t.Run("filters by metadata type across pages", func(t *testing.T) {
		got, hasMore := list(t, apiv2.ListFunctionsOpts{Limit: 2, MetadataType: "agent"})
		require.Equal(t, []string{"agents/planner", "agents/writer"}, got)
		require.True(t, hasMore)

		result, err := provider.ListFunctions(t.Context(), apiv2.ListFunctionsOpts{Limit: 2, MetadataType: "agent"})
		require.NoError(t, err)
		got, hasMore = list(t, apiv2.ListFunctionsOpts{Limit: 2, MetadataType: "agent", Cursor: result.Functions[1].ID})
		require.Equal(t, []string{"agents/reviewer"}, got)
		require.False(t, hasMore)
	})

	t.Run("returns no functions for an unused metadata type", func(t *testing.T) {
		got, hasMore := list(t, apiv2.ListFunctionsOpts{Limit: 1, MetadataType: "missing"})
		require.Empty(t, got)
		require.False(t, hasMore)
	})

	t.Run("keeps metadata on returned functions", func(t *testing.T) {
		result, err := provider.ListFunctions(t.Context(), apiv2.ListFunctionsOpts{Limit: 1})
		require.NoError(t, err)
		require.Equal(t, "agent", result.Functions[0].Function.Metadata["type"])
	})
}

func TestListFunctionsHTTP(t *testing.T) {
	ds := newTestDevServer(t)
	seedListFunctions(t, ds)
	provider := NewFunctionProvider(ds.Data, nil, nil)
	params := apiParams{
		CQRS: ds.Data, Functions: provider, Clients: &redisClients{}, Devserver: &devserver{},
		DualWrite: &dualWrite{data: ds.Data},
	}
	handler, err := apiv2.NewHTTPHandler(t.Context(), params.v2ServiceOptions(), apiv2.HTTPHandlerOptions{}, apiv2base.NewBase())
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/functions?metadataType=agent&limit=2", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body struct {
		Data []struct {
			ID         string `json:"id"`
			IsArchived bool   `json:"isArchived"`
			IsPaused   bool   `json:"isPaused"`
			App        struct {
				ID string `json:"id"`
			} `json:"app"`
			Triggers []struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			} `json:"triggers"`
			Metadata map[string]any `json:"metadata"`
		} `json:"data"`
		Page struct {
			HasMore bool   `json:"hasMore"`
			Cursor  string `json:"cursor"`
		} `json:"page"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Data, 2)
	require.Equal(t, "planner", body.Data[0].ID)
	require.Equal(t, "agents", body.Data[0].App.ID)
	require.Equal(t, "EVENT", body.Data[0].Triggers[0].Type)
	require.Equal(t, "agent/planner", body.Data[0].Triggers[0].Value)
	require.Equal(t, "Plans", body.Data[0].Metadata["card"].(map[string]any)["description"])
	require.True(t, body.Page.HasMore)
	require.Equal(t, "00000000-0000-0000-0000-000000000003", body.Page.Cursor)

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/functions?metadataType=agent&limit=2&cursor="+body.Page.Cursor, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	cursor := body.Page.Cursor
	body.Data, body.Page.HasMore, body.Page.Cursor = nil, false, ""
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotEqual(t, cursor, body.Page.Cursor)
	require.Len(t, body.Data, 1)
	require.Equal(t, "reviewer", body.Data[0].ID)
	require.False(t, body.Page.HasMore)
}

func TestFunctionProviderListFunctionsArchived(t *testing.T) {
	ds := newTestDevServer(t)
	seedListFunctions(t, ds)
	// Archive the billing invoice and the agents reviewer. The "gone" app's
	// function is excluded because its app is archived, whatever the mode.
	require.NoError(t, ds.Data.DeleteFunctionsByIDs(t.Context(), []uuid.UUID{
		uuid.MustParse("00000000-0000-0000-0000-000000000002"),
		uuid.MustParse("00000000-0000-0000-0000-000000000005"),
	}))
	provider := NewFunctionProvider(ds.Data, nil, nil)

	list := func(t *testing.T, opts apiv2.ListFunctionsOpts) ([]string, bool) {
		t.Helper()
		result, err := provider.ListFunctions(t.Context(), opts)
		require.NoError(t, err)
		var got []string
		for _, fn := range result.Functions {
			require.Equal(t, opts.Archived, !fn.ArchivedAt.IsZero())
			got = append(got, fn.AppName+"/"+fn.Function.Slug)
		}
		return got, result.HasMore
	}

	t.Run("hides archived functions by default", func(t *testing.T) {
		got, _ := list(t, apiv2.ListFunctionsOpts{Limit: 20})
		require.Equal(t, []string{"agents/planner", "agents/writer", "billing/thread"}, got)
	})

	t.Run("returns only archived functions and skips archived apps", func(t *testing.T) {
		got, hasMore := list(t, apiv2.ListFunctionsOpts{Limit: 20, Archived: true})
		require.Equal(t, []string{"billing/invoice", "agents/reviewer"}, got)
		require.False(t, hasMore)
	})

	t.Run("pages archived functions with a cursor", func(t *testing.T) {
		result, err := provider.ListFunctions(t.Context(), apiv2.ListFunctionsOpts{Limit: 1, Archived: true})
		require.NoError(t, err)
		require.True(t, result.HasMore)
		require.Len(t, result.Functions, 1)

		got, hasMore := list(t, apiv2.ListFunctionsOpts{Limit: 1, Archived: true, Cursor: result.Functions[0].ID})
		require.Equal(t, []string{"agents/reviewer"}, got)
		require.False(t, hasMore)
	})

	t.Run("combines with metadata type", func(t *testing.T) {
		got, _ := list(t, apiv2.ListFunctionsOpts{Limit: 20, Archived: true, MetadataType: "agent"})
		require.Equal(t, []string{"agents/reviewer"}, got)
	})
}

func TestListFunctionsHTTPArchived(t *testing.T) {
	ds := newTestDevServer(t)
	seedListFunctions(t, ds)
	require.NoError(t, ds.Data.DeleteFunctionsByIDs(t.Context(), []uuid.UUID{uuid.MustParse("00000000-0000-0000-0000-000000000005")}))
	provider := NewFunctionProvider(ds.Data, nil, nil)
	params := apiParams{
		CQRS: ds.Data, Functions: provider, Clients: &redisClients{}, Devserver: &devserver{},
		DualWrite: &dualWrite{data: ds.Data},
	}
	handler, err := apiv2.NewHTTPHandler(t.Context(), params.v2ServiceOptions(), apiv2.HTTPHandlerOptions{}, apiv2base.NewBase())
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/functions?archived=true", nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body struct {
		Data []struct {
			ID         string `json:"id"`
			IsArchived bool   `json:"isArchived"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Data, 1)
	require.Equal(t, "reviewer", body.Data[0].ID)
	require.True(t, body.Data[0].IsArchived)
}
