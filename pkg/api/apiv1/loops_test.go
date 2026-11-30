package apiv1

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api/apiv1/apiv1auth"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/publicerr"
	"github.com/stretchr/testify/require"
)

type loopStateFunctionReader struct {
	cqrs.FunctionReader
	fns []*cqrs.Function
}

func (r loopStateFunctionReader) GetFunctionsByAppExternalID(context.Context, uuid.UUID, string) ([]*cqrs.Function, error) {
	return r.fns, nil
}

type loopStateStore struct {
	loops.Store
	snap  loops.Snapshot
	err   error
	got   loops.ID
	loads int
}

func (s *loopStateStore) Load(_ context.Context, id loops.ID) (loops.Snapshot, error) {
	s.got = id
	s.loads++
	return s.snap, s.err
}

func getLoopState(t *testing.T, store *loopStateStore, fns []*cqrs.Function, query url.Values) *httptest.ResponseRecorder {
	t.Helper()

	opts := Opts{
		AuthFinder:     apiv1auth.NilAuthFinder,
		FunctionReader: loopStateFunctionReader{fns: fns},
	}
	if store != nil {
		opts.LoopStore = store
	}
	router := router{API: &API{opts: opts}}

	req := httptest.NewRequest(http.MethodGet, "/v1/apps/app/functions/app-fn/loop?"+query.Encode(), nil)
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("appName", "app")
	routeCtx.URLParams.Add("fnSlug", "app-fn")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
	rec := httptest.NewRecorder()

	router.getLoopState(rec, req)
	return rec
}

func TestGetLoopStateReturnsCommittedState(t *testing.T) {
	fn := &cqrs.Function{ID: uuid.New(), Slug: "app-fn"}
	other := &cqrs.Function{ID: uuid.New(), Slug: "app-other"}

	for _, tc := range []struct {
		name  string
		snap  loops.Snapshot
		err   error
		query url.Values
		want  string
	}{
		{
			name:  "committed state",
			snap:  loops.Snapshot{State: json.RawMessage(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}},
			want:  `{"state":{"n":1},"version":3}`,
		},
		{
			name:  "not expired yet",
			snap:  loops.Snapshot{State: json.RawMessage(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(time.Hour)},
			query: url.Values{"key": {"k"}},
			want:  `{"state":{"n":1},"version":3}`,
		},
		{
			name:  "caller has an older version",
			snap:  loops.Snapshot{State: json.RawMessage(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {"2"}},
			want:  `{"state":{"n":1},"version":3}`,
		},
		{
			name:  "caller has this version",
			snap:  loops.Snapshot{State: json.RawMessage(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {"3"}},
			want:  `{"version":3,"unchanged":true}`,
		},
		{
			name:  "version is not a number",
			snap:  loops.Snapshot{State: json.RawMessage(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {"three"}},
			want:  `{"state":{"n":1},"version":3}`,
		},
		{
			name:  "opened and never committed",
			snap:  loops.Snapshot{},
			query: url.Values{"key": {"k"}},
			want:  `{"state":null,"version":0}`,
		},
		{
			name:  "never committed and caller says version 0",
			snap:  loops.Snapshot{},
			query: url.Values{"key": {"k"}, "version": {"0"}},
			want:  `{"state":null,"version":0}`,
		},
		{
			name:  "no instance",
			err:   loops.ErrNotFound,
			query: url.Values{"key": {"k"}},
			want:  `{"state":null,"version":0}`,
		},
		{
			name:  "expired",
			snap:  loops.Snapshot{State: json.RawMessage(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(-time.Minute)},
			query: url.Values{"key": {"k"}},
			want:  `{"state":null,"version":0}`,
		},
		{
			name:  "expired and caller has its version",
			snap:  loops.Snapshot{State: json.RawMessage(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(-time.Minute)},
			query: url.Values{"key": {"k"}, "version": {"3"}},
			want:  `{"state":null,"version":0}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &loopStateStore{snap: tc.snap, err: tc.err}

			rec := getLoopState(t, store, []*cqrs.Function{other, fn}, tc.query)

			require.Equal(t, http.StatusOK, rec.Code)
			require.JSONEq(t, tc.want, rec.Body.String())
			require.Equal(t, loops.NewID(
				domain.NewTenant(consts.DevServerAccountID, consts.DevServerEnvID),
				fn.ID,
				"k",
			), store.got)
		})
	}
}

func TestGetLoopStateErrors(t *testing.T) {
	fn := &cqrs.Function{ID: uuid.New(), Slug: "app-fn"}

	for _, tc := range []struct {
		name    string
		store   *loopStateStore
		fns     []*cqrs.Function
		query   url.Values
		status  int
		message string
	}{
		{
			name:    "loops are not enabled",
			fns:     []*cqrs.Function{fn},
			query:   url.Values{"key": {"k"}},
			status:  http.StatusNotImplemented,
			message: "loops are not enabled",
		},
		{
			name:    "no key",
			store:   &loopStateStore{},
			fns:     []*cqrs.Function{fn},
			query:   url.Values{},
			status:  http.StatusBadRequest,
			message: "A loop key is required",
		},
		{
			name:    "function is not in the app",
			store:   &loopStateStore{},
			fns:     []*cqrs.Function{{ID: uuid.New(), Slug: "app-other"}},
			query:   url.Values{"key": {"k"}},
			status:  http.StatusNotFound,
			message: "Function not found",
		},
		{
			name:    "store fails",
			store:   &loopStateStore{err: errors.New("storage unavailable")},
			fns:     []*cqrs.Function{fn},
			query:   url.Values{"key": {"k"}},
			status:  http.StatusInternalServerError,
			message: "Unable to load loop state",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := getLoopState(t, tc.store, tc.fns, tc.query)

			require.Equal(t, tc.status, rec.Code)

			var response publicerr.Error
			require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
			require.Equal(t, tc.message, response.Message)
			require.Equal(t, tc.status, response.Status)

			if tc.store != nil && tc.status != http.StatusInternalServerError {
				require.Zero(t, tc.store.loads)
			}
		})
	}
}
