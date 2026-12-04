package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/inngest/inngest/pkg/execution/loops"
	"github.com/inngest/inngest/pkg/execution/state/kv/kvredis"
	"github.com/inngest/inngest/pkg/execution/state/redis_state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/oklog/ulid/v2"
	"github.com/redis/rueidis"
	"github.com/stretchr/testify/require"
)

func TestGetLoopInboxHTTP(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rc, err := rueidis.NewClient(rueidis.ClientOption{
		InitAddress:  []string{mr.Addr()},
		DisableCache: true,
	})
	require.NoError(t, err)
	t.Cleanup(rc.Close)

	uc := redis_state.NewUnshardedClient(rc, redis_state.StateDefaultKey, redis_state.QueueDefaultKey)
	sc := redis_state.NewShardedClient(redis_state.ShardedClientOpts{
		UnshardedClient:        uc,
		FunctionRunStateClient: rc,
		BatchClient:            rc,
		StateDefaultKey:        redis_state.StateDefaultKey,
		QueueDefaultKey:        redis_state.QueueDefaultKey,
		FnRunIsSharded:         redis_state.AlwaysShardOnRun,
	})
	sm, err := redis_state.New(ctx, redis_state.WithShardedClient(sc), redis_state.WithPauseDeleter(redis_state.NewPauseStore(uc)))
	require.NoError(t, err)
	runService := redis_state.MustRunServiceV2(sm)

	inboxStore := loops.NewInboxStore(kvredis.New(rc, "{kv}:"))
	handler, err := NewHTTPHandler(ctx, ServiceOptions{
		LoopInbox: NewStateLoopInboxProvider(StateLoopInboxProviderOptions{
			State:     runService,
			LoopInbox: inboxStore,
			Auth: func(ctx context.Context) (uuid.UUID, error) {
				return consts.DevServerAccountID, nil
			},
		}),
	}, HTTPHandlerOptions{}, apiv2base.NewBase())
	require.NoError(t, err)

	runID := ulid.Make()
	fnID := uuid.New()
	wsID := consts.DevServerEnvID
	loopID := ulid.Make()
	tenant := domain.NewTenant(consts.DevServerAccountID, wsID)

	_, err = runService.Create(ctx, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: statev2.ID{
				RunID:      runID,
				FunctionID: fnID,
				Tenant: statev2.Tenant{
					AccountID: consts.DevServerAccountID,
					EnvID:     wsID,
				},
			},
			Config: *statev2.InitConfig(&statev2.Config{}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"app/test"}`)},
	})
	require.NoError(t, err)

	in := loops.Inbox{
		Tenant: tenant,
		LoopID: loopID,
		Name:   "orders",
	}
	ev1 := loops.InboxEvent{ID: ulid.Make(), Event: json.RawMessage(`{"name":"app/order","data":{"n":1}}`)}
	ev2 := loops.InboxEvent{ID: ulid.Make(), Event: json.RawMessage(`{"name":"app/order","data":{"n":2}}`)}
	ev3 := loops.InboxEvent{ID: ulid.Make(), Event: json.RawMessage(`{"name":"app/order","data":{"n":3}}`)}
	require.NoError(t, inboxStore.Push(ctx, in, ev1))
	require.NoError(t, inboxStore.Push(ctx, in, ev2))
	stat12, err := inboxStore.Stat(ctx, in)
	require.NoError(t, err)
	require.NoError(t, inboxStore.Push(ctx, in, ev3))

	// the run saved ev1 and ev2.  ev3 arrived after its first request.
	_, err = inboxStore.SaveSnapshot(ctx, tenant, runID, loops.InboxSnapshot{
		LoopID: loopID,
		Inboxes: map[string]loops.InboxWatermark{
			"orders": {Count: stat12.Count, MaxSeq: stat12.LastSeq},
			"empty":  {},
		},
	})
	require.NoError(t, err)

	type respEnvelope struct {
		Data []struct {
			ID    string         `json:"id"`
			Event map[string]any `json:"event"`
		} `json:"data"`
		Metadata struct {
			FetchedAt string `json:"fetchedAt"`
		} `json:"metadata"`
	}

	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	t.Run("returns saved events in v2 envelope", func(t *testing.T) {
		rec := doGet("/execution/runs/" + runID.String() + "/loop/inboxes/orders")
		require.Equal(t, http.StatusOK, rec.Code)
		var got respEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.NotEmpty(t, got.Metadata.FetchedAt)
		require.Len(t, got.Data, 2)
		require.Equal(t, ev1.ID.String(), got.Data[0].ID)
		require.Equal(t, "app/order", got.Data[0].Event["name"])
		require.Equal(t, ev2.ID.String(), got.Data[1].ID)
	})

	t.Run("respects limit query param", func(t *testing.T) {
		rec := doGet("/execution/runs/" + runID.String() + "/loop/inboxes/orders?limit=1")
		require.Equal(t, http.StatusOK, rec.Code)
		var got respEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Len(t, got.Data, 1)
		require.Equal(t, ev1.ID.String(), got.Data[0].ID)
	})

	t.Run("limit above the saved events returns all saved events", func(t *testing.T) {
		rec := doGet("/execution/runs/" + runID.String() + "/loop/inboxes/orders?limit=10")
		require.Equal(t, http.StatusOK, rec.Code)
		var got respEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Len(t, got.Data, 2)
	})

	t.Run("empty or unknown inbox returns empty data array", func(t *testing.T) {
		for _, name := range []string{"empty", "unknown"} {
			rec := doGet("/execution/runs/" + runID.String() + "/loop/inboxes/" + name)
			require.Equal(t, http.StatusOK, rec.Code)
			var got respEnvelope
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.Empty(t, got.Data)
		}
	})

	t.Run("invalid runID or limit returns 400", func(t *testing.T) {
		require.Equal(t, http.StatusBadRequest, doGet("/execution/runs/not-a-ulid/loop/inboxes/orders").Code)
		require.Equal(t, http.StatusBadRequest, doGet("/execution/runs/"+runID.String()+"/loop/inboxes/orders?limit=0").Code)
	})

	t.Run("missing run returns 410", func(t *testing.T) {
		require.Equal(t, http.StatusGone, doGet("/execution/runs/"+ulid.Make().String()+"/loop/inboxes/orders").Code)
	})

	// another attempt of the run committed and removed ev1.  the response
	// has only the saved events that are left, and not ev3, which arrived
	// later.
	t.Run("returns only saved events that are still in the inbox", func(t *testing.T) {
		require.NoError(t, inboxStore.Remove(ctx, in, []ulid.ULID{ev1.ID}))
		rec := doGet("/execution/runs/" + runID.String() + "/loop/inboxes/orders")
		require.Equal(t, http.StatusOK, rec.Code)
		var got respEnvelope
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Len(t, got.Data, 1)
		require.Equal(t, ev2.ID.String(), got.Data[0].ID)
	})
}

// failingStateLoader fails every LoadMetadata call with err.
type failingStateLoader struct {
	statev2.StateLoader
	err error
}

func (m failingStateLoader) LoadMetadata(context.Context, statev2.ID, ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	return statev2.Metadata{}, m.err
}

// TestGetLoopInboxStateErrors checks that only a run that is gone is reported
// as gone.  any other error from the state store can pass, so the SDK must
// retry it.
func TestGetLoopInboxStateErrors(t *testing.T) {
	ctx := context.Background()
	get := func(err error) error {
		p := NewStateLoopInboxProvider(StateLoopInboxProviderOptions{
			State: failingStateLoader{
				err: err,
			},
			Auth: func(ctx context.Context) (uuid.UUID, error) {
				return consts.DevServerAccountID, nil
			},
		})
		_, err = p.GetLoopInbox(ctx, ulid.Make(), "orders", 0)
		return err
	}

	err := get(fmt.Errorf("failed to load metadata: %w", statev2.ErrRunNotFound))
	require.ErrorIs(t, err, ErrLoopRunStateGone)

	err = get(fmt.Errorf("failed to load metadata: %w", statev2.ErrMetadataNotFound))
	require.ErrorIs(t, err, ErrLoopRunStateGone)

	err = get(errors.New("i/o timeout"))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrLoopRunStateGone)
}
