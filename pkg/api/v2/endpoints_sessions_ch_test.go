package apiv2

import (
	"context"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	"github.com/inngest/inngest/pkg/consts"
	chdb "github.com/inngest/inngest/pkg/db/clickhouse"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func newTestSessionsClickHouse(t *testing.T) *chdriver.Handle {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	h, err := chdriver.Open(ctx, chdriver.Options{
		Mode:     chdriver.ModeSubprocess,
		Database: "apiv2_sessions_test",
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

func insertCHSessionRun(
	t *testing.T,
	conn driver.Conn,
	appID, functionID uuid.UUID,
	runID, sessionKey, sessionID, runStatus string,
	queuedAt time.Time,
) {
	t.Helper()
	ts := queuedAt.UTC()
	ended := ts.Add(time.Second)
	batch, err := conn.PrepareBatch(t.Context(), `
INSERT INTO runs
  (account_id, env_id, run_id, queued_at, scheduled_at, started_at, ended_at,
   app_id, app_name, function_id, function_slug, triggering_event_name,
   status, inputs, output, error, attributes, event_ids,
   is_deferred, defer_parent_fn_slug, defer_parent_run_ids, trace_id,
   `+"`sessions.key`, `sessions.id`"+`, ingested_at)`)
	require.NoError(t, err)
	defer batch.Close()
	require.NoError(t, batch.Append(
		consts.DevServerAccountID, consts.DevServerEnvID, runID, ts, ts, &ts, &ended,
		appID, "app", functionID, "app-fn", "test/event",
		runStatus, []string{`{"name":"test/event","data":{}}`}, (*string)(nil), (*string)(nil),
		map[string]string{}, []string{},
		false, "", []string{}, "trace-"+runID,
		[]string{sessionKey}, []string{sessionID}, ended,
	))
	require.NoError(t, batch.Send())
}

func TestClickHouseSessions_EmptyPaginationAndErrors(t *testing.T) {
	h := newTestSessionsClickHouse(t)
	service := NewService(ServiceOptions{ClickHouse: h})
	ctx := t.Context()

	t.Run("empty results preserve envelope and page shape", func(t *testing.T) {
		keysResp, err := service.ListSessionKeys(ctx, &apiv2.ListSessionKeysRequest{})
		require.NoError(t, err)
		require.Empty(t, keysResp.Data)
		require.NotNil(t, keysResp.Metadata.GetFetchedAt())
		require.NotNil(t, keysResp.Page)
		require.False(t, keysResp.Page.HasMore)
		require.Nil(t, keysResp.Page.Cursor)
		require.Equal(t, int32(defaultSessionKeysLimit), keysResp.Page.Limit)

		sessionsResp, err := service.ListSessions(ctx, &apiv2.ListSessionsRequest{SessionKey: "user"})
		require.NoError(t, err)
		require.Empty(t, sessionsResp.Data)
		require.NotNil(t, sessionsResp.Metadata.GetFetchedAt())
		require.False(t, sessionsResp.Page.HasMore)
		require.Nil(t, sessionsResp.Page.Cursor)

		runsResp, err := service.ListSessionRuns(ctx, &apiv2.ListSessionRunsRequest{SessionKey: "user", SessionId: "u1"})
		require.NoError(t, err)
		require.Empty(t, runsResp.Data)
		require.NotNil(t, runsResp.Metadata.GetFetchedAt())
		require.False(t, runsResp.Page.HasMore)
		require.Nil(t, runsResp.Page.Cursor)
	})

	appID, functionID := uuid.New(), uuid.New()
	now := time.Now().UTC().Truncate(time.Millisecond)
	insertCHSessionRun(t, h.Write, appID, functionID, "r1", "user", "u1", "Completed", now.Add(-4*time.Minute))
	insertCHSessionRun(t, h.Write, appID, functionID, "r2", "user", "u1", "Failed", now.Add(-3*time.Minute))
	insertCHSessionRun(t, h.Write, appID, functionID, "r3", "user", "u2", "Completed", now.Add(-2*time.Minute))
	insertCHSessionRun(t, h.Write, appID, functionID, "r4", "org", "o1", "Completed", now.Add(-1*time.Minute))

	t.Run("single-page and multi-page session keys", func(t *testing.T) {
		all, err := service.ListSessionKeys(ctx, &apiv2.ListSessionKeysRequest{})
		require.NoError(t, err)
		require.Len(t, all.Data, 2)
		require.False(t, all.Page.HasMore)
		require.Nil(t, all.Page.Cursor)

		limit := int32(1)
		page1, err := service.ListSessionKeys(ctx, &apiv2.ListSessionKeysRequest{Limit: &limit})
		require.NoError(t, err)
		require.Len(t, page1.Data, 1)
		require.True(t, page1.Page.HasMore)
		require.NotNil(t, page1.Page.Cursor)

		page2, err := service.ListSessionKeys(ctx, &apiv2.ListSessionKeysRequest{Limit: &limit, Cursor: page1.Page.Cursor})
		require.NoError(t, err)
		require.Len(t, page2.Data, 1)
		require.False(t, page2.Page.HasMore)
		require.Nil(t, page2.Page.Cursor)
		require.ElementsMatch(t, []string{"user", "org"}, []string{page1.Data[0].Id, page2.Data[0].Id})
	})

	t.Run("single-page and multi-page sessions", func(t *testing.T) {
		all, err := service.ListSessions(ctx, &apiv2.ListSessionsRequest{SessionKey: "user"})
		require.NoError(t, err)
		require.Len(t, all.Data, 2)
		require.False(t, all.Page.HasMore)
		require.Nil(t, all.Page.Cursor)

		byID := map[string]*apiv2.SessionGroup{}
		for _, g := range all.Data {
			byID[g.Id] = g
		}
		require.Equal(t, int32(2), byID["u1"].RunCount)
		require.Equal(t, int32(1), byID["u1"].FailedRunCount)
		require.Len(t, byID["u1"].Functions, 1)
		require.Equal(t, "fn", byID["u1"].Functions[0].Id)
		require.Equal(t, "app-fn", byID["u1"].Functions[0].GetSlug())
		require.Equal(t, "app", byID["u1"].Functions[0].App.Id)

		limit := int32(1)
		page1, err := service.ListSessions(ctx, &apiv2.ListSessionsRequest{SessionKey: "user", Limit: &limit})
		require.NoError(t, err)
		require.Len(t, page1.Data, 1)
		require.True(t, page1.Page.HasMore)
		require.NotNil(t, page1.Page.Cursor)

		page2, err := service.ListSessions(ctx, &apiv2.ListSessionsRequest{SessionKey: "user", Limit: &limit, Cursor: page1.Page.Cursor})
		require.NoError(t, err)
		require.Len(t, page2.Data, 1)
		require.False(t, page2.Page.HasMore)
		require.Nil(t, page2.Page.Cursor)
		require.ElementsMatch(t, []string{"u1", "u2"}, []string{page1.Data[0].Id, page2.Data[0].Id})
	})

	t.Run("single-page and multi-page session runs", func(t *testing.T) {
		all, err := service.ListSessionRuns(ctx, &apiv2.ListSessionRunsRequest{SessionKey: "user", SessionId: "u1"})
		require.NoError(t, err)
		require.Len(t, all.Data, 2)
		require.False(t, all.Page.HasMore)
		require.Nil(t, all.Page.Cursor)

		limit := int32(1)
		page1, err := service.ListSessionRuns(ctx, &apiv2.ListSessionRunsRequest{SessionKey: "user", SessionId: "u1", Limit: &limit})
		require.NoError(t, err)
		require.Len(t, page1.Data, 1)
		require.True(t, page1.Page.HasMore)
		require.NotNil(t, page1.Page.Cursor)

		page2, err := service.ListSessionRuns(ctx, &apiv2.ListSessionRunsRequest{SessionKey: "user", SessionId: "u1", Limit: &limit, Cursor: page1.Page.Cursor})
		require.NoError(t, err)
		require.Len(t, page2.Data, 1)
		require.False(t, page2.Page.HasMore)
		require.Nil(t, page2.Page.Cursor)
		require.ElementsMatch(t, []string{"r1", "r2"}, []string{page1.Data[0].Id, page2.Data[0].Id})
	})

	t.Run("InvalidArgumentError maps to codes.InvalidArgument", func(t *testing.T) {
		badCursor := "not-a-valid-cursor!"
		_, err := service.ListSessionKeys(ctx, &apiv2.ListSessionKeysRequest{Cursor: &badCursor})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "Invalid cursor")

		_, err = service.ListSessions(ctx, &apiv2.ListSessionsRequest{SessionKey: "user", Cursor: &badCursor})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "Invalid cursor")

		_, err = service.ListSessionRuns(ctx, &apiv2.ListSessionRunsRequest{SessionKey: "user", SessionId: "u1", Cursor: &badCursor})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "Invalid cursor")

		_, err = service.ListSessions(ctx, &apiv2.ListSessionsRequest{
			SessionKey: "user",
			From:       timestamppb.New(now),
			Until:      timestamppb.New(now.Add(-time.Hour)),
		})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "Invalid time range")

		// Cross-listing cursor rejection.
		limit := int32(1)
		sessionsPage1, err := service.ListSessions(ctx, &apiv2.ListSessionsRequest{SessionKey: "user", Limit: &limit})
		require.NoError(t, err)
		require.NotNil(t, sessionsPage1.Page.Cursor)

		_, err = service.ListSessionRuns(ctx, &apiv2.ListSessionRunsRequest{
			SessionKey: "user",
			SessionId:  "u1",
			Cursor:     sessionsPage1.Page.Cursor,
		})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "Invalid cursor")
	})
}
