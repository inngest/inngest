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
	"github.com/inngest/inngest/pkg/execution/objects"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type objectStateStore struct {
	snap  objects.Snapshot
	err   error
	got   objects.ID
	loads int
}

func (s *objectStateStore) Load(_ context.Context, id objects.ID) (objects.Snapshot, error) {
	s.got = id
	s.loads++
	return s.snap, s.err
}

type objectStateBody struct {
	Data     json.RawMessage `json:"data"`
	Metadata struct {
		FetchedAt string `json:"fetchedAt"`
	} `json:"metadata"`
	Errors []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
}

// getObjectState calls the route over HTTP for function "fn" of app "app".  a
// nil fn means the function is not in the app.
func getObjectState(t *testing.T, store *objectStateStore, fn *inngest.DeployedFunction, query url.Values) (int, objectStateBody) {
	t.Helper()

	functions := &mockFunctionProvider{}
	if fn != nil {
		functions.On("GetFunctionByApp", mock.Anything, "app", "fn").Return(*fn, nil).Maybe()
	} else {
		functions.On("GetFunctionByApp", mock.Anything, "app", "fn").Return(inngest.DeployedFunction{}, ErrFunctionNotFound).Maybe()
	}

	opts := ServiceOptions{Functions: functions}
	if store != nil {
		opts.ObjectStates = store
	}
	handler, err := NewHTTPHandler(t.Context(), opts, HTTPHandlerOptions{}, apiv2base.NewBase())
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/apps/app/functions/fn/object?"+query.Encode(), nil))
	raw, err := io.ReadAll(rec.Body)
	require.NoError(t, err)
	var body objectStateBody
	require.NoError(t, json.Unmarshal(raw, &body), string(raw))
	return rec.Code, body
}

// two instances of one key: each Open of a key makes a new one.
var (
	objectA = ulid.MustParse("01J0000000000000000000000A")
	objectB = ulid.MustParse("01J0000000000000000000000B")
)

func TestGetObjectStateReturnsCommittedState(t *testing.T) {
	fn := inngest.DeployedFunction{ID: uuid.New(), AccountID: uuid.New(), EnvironmentID: uuid.New()}

	for _, tc := range []struct {
		name  string
		snap  objects.Snapshot
		err   error
		query url.Values
		want  string
	}{
		{
			name:  "committed state",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}},
			want:  `{"state":{"n":1},"version":"` + objectA.String() + `:3"}`,
		},
		{
			name:  "state that is not a JSON object",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`[1,"two"]`), Counter: 1},
			query: url.Values{"key": {"k"}},
			want:  `{"state":[1,"two"],"version":"` + objectA.String() + `:1"}`,
		},
		{
			name:  "not expired yet",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(time.Hour)},
			query: url.Values{"key": {"k"}},
			want:  `{"state":{"n":1},"version":"` + objectA.String() + `:3"}`,
		},
		{
			name:  "caller has an older version",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {objectA.String() + ":2"}},
			want:  `{"state":{"n":1},"version":"` + objectA.String() + `:3"}`,
		},
		{
			name:  "caller has this version",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {objectA.String() + ":3"}},
			want:  `{"version":"` + objectA.String() + `:3","unchanged":true}`,
		},
		{
			name:  "state strings that look like API enum names",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"status":"FUNCTION_RUN_STATUS_FAILED","seen":["SANDBOX_STATUS_RUNNING"]}`), Counter: 1},
			query: url.Values{"key": {"k"}},
			want:  `{"state":{"status":"FUNCTION_RUN_STATUS_FAILED","seen":["SANDBOX_STATUS_RUNNING"]},"version":"` + objectA.String() + `:1"}`,
		},
		{
			name:  "caller has the same commit count of an earlier instance",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":2}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {objectB.String() + ":3"}},
			want:  `{"state":{"n":2},"version":"` + objectA.String() + `:3"}`,
		},
		{
			name:  "caller sends a bare commit count",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":1}`), Counter: 3},
			query: url.Values{"key": {"k"}, "version": {"3"}},
			want:  `{"state":{"n":1},"version":"` + objectA.String() + `:3"}`,
		},
		{
			name:  "opened and never committed",
			snap:  objects.Snapshot{},
			query: url.Values{"key": {"k"}},
			want:  `{"state":null}`,
		},
		{
			name:  "never committed and caller says version 0",
			snap:  objects.Snapshot{},
			query: url.Values{"key": {"k"}, "version": {"0"}},
			want:  `{"state":null}`,
		},
		{
			name:  "no instance",
			err:   objects.ErrNotFound,
			query: url.Values{"key": {"k"}},
			want:  `{"state":null}`,
		},
		{
			name:  "expired",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(-time.Minute)},
			query: url.Values{"key": {"k"}},
			want:  `{"state":null}`,
		},
		{
			name:  "expired and caller has its version",
			snap:  objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":1}`), Counter: 3, ExpiresAt: time.Now().Add(-time.Minute)},
			query: url.Values{"key": {"k"}, "version": {objectA.String() + ":3"}},
			want:  `{"state":null}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &objectStateStore{snap: tc.snap, err: tc.err}

			status, body := getObjectState(t, store, &fn, tc.query)

			require.Equal(t, http.StatusOK, status)
			require.JSONEq(t, tc.want, string(body.Data))
			require.NotEmpty(t, body.Metadata.FetchedAt)
			require.Equal(t, objects.NewID(
				domain.NewTenant(fn.AccountID, fn.EnvironmentID),
				fn.ID,
				"k",
			), store.got)
		})
	}
}

func TestGetObjectStateScope(t *testing.T) {
	fn := inngest.DeployedFunction{ID: uuid.New(), AccountID: uuid.New(), EnvironmentID: uuid.New()}
	store := &objectStateStore{snap: objects.Snapshot{ObjectID: objectA, State: []byte(`{"n":1}`), Counter: 1}}

	status, body := getObjectState(t, store, &fn, url.Values{"key": {"k"}, "scope": {"user_1"}})

	require.Equal(t, http.StatusOK, status)
	require.JSONEq(t, `{"state":{"n":1},"version":"`+objectA.String()+`:1"}`, string(body.Data))
	want := objects.NewScopedID(domain.NewTenant(fn.AccountID, fn.EnvironmentID), fn.ID, "user_1", "k")
	require.Equal(t, want, store.got)
	require.NotEqual(t, objects.NewID(want.Tenant, fn.ID, "k").InstanceID(), store.got.InstanceID())
}

func TestGetObjectStateErrors(t *testing.T) {
	fn := inngest.DeployedFunction{ID: uuid.New(), AccountID: uuid.New(), EnvironmentID: uuid.New()}

	for _, tc := range []struct {
		name    string
		store   *objectStateStore
		fn      *inngest.DeployedFunction
		query   url.Values
		status  int
		code    string
		message string
	}{
		{
			name:    "objects are not enabled",
			fn:      &fn,
			query:   url.Values{"key": {"k"}},
			status:  http.StatusNotImplemented,
			code:    apiv2base.ErrorNotImplemented,
			message: "Get object state is not implemented",
		},
		{
			name:    "no key",
			store:   &objectStateStore{},
			fn:      &fn,
			query:   url.Values{},
			status:  http.StatusBadRequest,
			code:    apiv2base.ErrorMissingField,
			message: "An object key is required",
		},
		{
			name:    "function is not in the app",
			store:   &objectStateStore{},
			query:   url.Values{"key": {"k"}},
			status:  http.StatusNotFound,
			code:    apiv2base.ErrorNotFound,
			message: "Function not found",
		},
		{
			name:    "store fails",
			store:   &objectStateStore{err: errors.New("storage unavailable")},
			fn:      &fn,
			query:   url.Values{"key": {"k"}},
			status:  http.StatusInternalServerError,
			code:    apiv2base.ErrorInternalError,
			message: "Unable to load object state",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := getObjectState(t, tc.store, tc.fn, tc.query)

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
