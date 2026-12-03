package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type loopStateStore struct {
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

type loopStateBody struct {
	Data     json.RawMessage `json:"data"`
	Metadata struct {
		FetchedAt string `json:"fetchedAt"`
	} `json:"metadata"`
	Errors []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

// getLoopState calls the route over HTTP for function "fn" of app "app".  a
// nil fn means the function is not in the app.
func getLoopState(t *testing.T, store *loopStateStore, fn *inngest.DeployedFunction, query url.Values) (int, loopStateBody) {
	t.Helper()

	functions := &mockFunctionProvider{}
	if fn != nil {
		functions.On("GetFunctionByApp", mock.Anything, "app", "fn").Return(*fn, nil).Maybe()
	} else {
		functions.On("GetFunctionByApp", mock.Anything, "app", "fn").Return(inngest.DeployedFunction{}, ErrFunctionNotFound).Maybe()
	}

	opts := ServiceOptions{Functions: functions}
	if store != nil {
		opts.LoopStates = store
	}
	handler, err := NewHTTPHandler(t.Context(), opts, HTTPHandlerOptions{}, apiv2base.NewBase())
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/apps/app/functions/fn/loop?"+query.Encode(), nil))
	raw, err := io.ReadAll(rec.Body)
	require.NoError(t, err)
	var body loopStateBody
	require.NoError(t, json.Unmarshal(raw, &body), string(raw))
	return rec.Code, body
}

// two instances of one key: each Open of a key makes a new one.
var (
	loopA = ulid.MustParse("01J0000000000000000000000A")
	loopB = ulid.MustParse("01J0000000000000000000000B")
)

func TestGetLoopStateReturnsCommittedState(t *testing.T) {
	fn := inngest.DeployedFunction{ID: uuid.New(), AccountID: uuid.New(), EnvironmentID: uuid.New()}

	for _, tc := range []struct {
		name  string
		snap  loops.Snapshot
		err   error
		query url.Values
		want  string
	}{
		{
			name:  "committed state",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}},
			want:  `{"state":{"n":1},"version":"` + loopA.String() + `:3"}`,
		},
		{
			name:  "state that is not an object",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`[1,"two"]`), Counter: 1},
			query: url.Values{"key": {"k"}},
			want:  `{"state":[1,"two"],"version":"` + loopA.String() + `:1"}`,
		},
		{
			name:  "not expired yet",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(time.Hour)},
			query: url.Values{"key": {"k"}},
			want:  `{"state":{"n":1},"version":"` + loopA.String() + `:3"}`,
		},
		{
			name:  "caller has an older version",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {loopA.String() + ":2"}},
			want:  `{"state":{"n":1},"version":"` + loopA.String() + `:3"}`,
		},
		{
			name:  "caller has this version",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {loopA.String() + ":3"}},
			want:  `{"version":"` + loopA.String() + `:3","unchanged":true}`,
		},
		{
			name:  "state strings that look like API enum names",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"status":"FUNCTION_RUN_STATUS_FAILED","seen":["SANDBOX_STATUS_RUNNING"]}`), Counter: 1},
			query: url.Values{"key": {"k"}},
			want:  `{"state":{"status":"FUNCTION_RUN_STATUS_FAILED","seen":["SANDBOX_STATUS_RUNNING"]},"version":"` + loopA.String() + `:1"}`,
		},
		{
			name:  "caller has the same commit count of an earlier instance",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"n":2}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {loopB.String() + ":3"}},
			want:  `{"state":{"n":2},"version":"` + loopA.String() + `:3"}`,
		},
		{
			name:  "caller sends a bare commit count",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {"3"}},
			want:  `{"state":{"n":1},"version":"` + loopA.String() + `:3"}`,
		},
		{
			name:  "opened and never committed",
			snap:  loops.Snapshot{},
			query: url.Values{"key": {"k"}},
			want:  `{"state":null}`,
		},
		{
			name:  "never committed and caller says version 0",
			snap:  loops.Snapshot{},
			query: url.Values{"key": {"k"}, "version": {"0"}},
			want:  `{"state":null}`,
		},
		{
			name:  "no instance",
			err:   loops.ErrNotFound,
			query: url.Values{"key": {"k"}},
			want:  `{"state":null}`,
		},
		{
			name:  "expired",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(-time.Minute)},
			query: url.Values{"key": {"k"}},
			want:  `{"state":null}`,
		},
		{
			name:  "expired and caller has its version",
			snap:  loops.Snapshot{LoopID: loopA, State: []byte(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(-time.Minute)},
			query: url.Values{"key": {"k"}, "version": {loopA.String() + ":3"}},
			want:  `{"state":null}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &loopStateStore{snap: tc.snap, err: tc.err}

			status, body := getLoopState(t, store, &fn, tc.query)

			require.Equal(t, http.StatusOK, status)
			require.JSONEq(t, tc.want, string(body.Data))
			require.NotEmpty(t, body.Metadata.FetchedAt)
			require.Equal(t, loops.NewID(
				domain.NewTenant(fn.AccountID, fn.EnvironmentID),
				fn.ID,
				"k",
			), store.got)
		})
	}
}

func TestGetLoopStateScope(t *testing.T) {
	fn := inngest.DeployedFunction{ID: uuid.New(), AccountID: uuid.New(), EnvironmentID: uuid.New()}
	store := &loopStateStore{snap: loops.Snapshot{LoopID: loopA, State: []byte(`{"n":1}`), Counter: 1}}

	status, body := getLoopState(t, store, &fn, url.Values{"key": {"k"}, "scope": {"user_1"}})

	require.Equal(t, http.StatusOK, status)
	require.JSONEq(t, `{"state":{"n":1},"version":"`+loopA.String()+`:1"}`, string(body.Data))
	want := loops.NewScopedID(domain.NewTenant(fn.AccountID, fn.EnvironmentID), fn.ID, "user_1", "k")
	require.Equal(t, want, store.got)
	require.NotEqual(t, loops.NewID(want.Tenant, fn.ID, "k").InstanceID(), store.got.InstanceID())
}

func TestGetLoopStateErrors(t *testing.T) {
	fn := inngest.DeployedFunction{ID: uuid.New(), AccountID: uuid.New(), EnvironmentID: uuid.New()}

	for _, tc := range []struct {
		name    string
		store   *loopStateStore
		fn      *inngest.DeployedFunction
		query   url.Values
		status  int
		code    string
		message string
	}{
		{
			name:    "loops are not enabled",
			fn:      &fn,
			query:   url.Values{"key": {"k"}},
			status:  http.StatusNotImplemented,
			code:    apiv2base.ErrorNotImplemented,
			message: "Get loop state is not implemented",
		},
		{
			name:    "no key",
			store:   &loopStateStore{},
			fn:      &fn,
			query:   url.Values{},
			status:  http.StatusBadRequest,
			code:    apiv2base.ErrorMissingField,
			message: "A loop key is required",
		},
		{
			name:    "function is not in the app",
			store:   &loopStateStore{},
			query:   url.Values{"key": {"k"}},
			status:  http.StatusNotFound,
			code:    apiv2base.ErrorNotFound,
			message: "Function not found",
		},
		{
			name:    "store fails",
			store:   &loopStateStore{err: errors.New("storage unavailable")},
			fn:      &fn,
			query:   url.Values{"key": {"k"}},
			status:  http.StatusInternalServerError,
			code:    apiv2base.ErrorInternalError,
			message: "Unable to load loop state",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := getLoopState(t, tc.store, tc.fn, tc.query)

			require.Equal(t, tc.status, status)
			require.Len(t, body.Errors, 1)
			require.Equal(t, tc.code, body.Errors[0].Code)
			require.Equal(t, tc.message, body.Errors[0].Message)

			if tc.store != nil && tc.status != http.StatusInternalServerError {
				require.Zero(t, tc.store.loads)
			}
		})
	}
}
