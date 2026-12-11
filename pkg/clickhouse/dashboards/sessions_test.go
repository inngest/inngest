package dashboards

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/stretchr/testify/require"
)

func TestEscapeLikeSearch(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"user", "user"},
		{"100%", `100\%`},
		{"user_id", `user\_id`},
		{`a\b`, `a\\b`},
		{`\%_`, `\\\%\_`},
	}
	for _, tc := range tests {
		require.Equal(t, tc.want, escapeLikeSearch(tc.in), "input %q", tc.in)
	}
}

func TestSessionCursorRoundTripAndValidation(t *testing.T) {
	at := time.Date(2026, 6, 15, 10, 20, 30, 456000000, time.UTC)

	encoded, err := encodeSessionCursor("sess-123", "last_active_at", at)
	require.NoError(t, err)
	require.NotEmpty(t, encoded)

	decoded, err := decodeSessionCursor(encoded, "last_active_at")
	require.NoError(t, err)
	require.NotNil(t, decoded)
	require.Equal(t, "sess-123", decoded.id)
	require.Equal(t, at, decoded.at)

	// Empty cursor returns nil, nil.
	empty, err := decodeSessionCursor("", "last_active_at")
	require.NoError(t, err)
	require.Nil(t, empty)

	// Cursor from a different listing returns InvalidArgumentError.
	_, err = decodeSessionCursor(encoded, "queued_at")
	var iae *InvalidArgumentError
	require.ErrorAs(t, err, &iae)
	require.Contains(t, iae.Message, "not a cursor for this listing")

	// Malformed cursor returns InvalidArgumentError.
	_, err = decodeSessionCursor("!!!not-a-valid-cursor!!!", "queued_at")
	iae = nil
	require.ErrorAs(t, err, &iae)
	require.Contains(t, iae.Message, "invalid cursor")
}

func TestBuildSessionKeysSQL(t *testing.T) {
	accountID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	envID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	curAt := time.Date(2026, 5, 1, 12, 0, 0, 250000000, time.UTC)
	cursor, err := encodeSessionCursor("user", "created_at", curAt)
	require.NoError(t, err)

	t.Run("basic without search or cursor", func(t *testing.T) {
		q, args, err := buildSessionKeysSQL(Scope{
			AccountID:  accountID,
			EnvID:      envID,
			SessionKey: "ignored-key",
			SessionID:  "ignored-id",
			Limit:      10,
		})
		require.NoError(t, err)
		require.Contains(t, q, "WITH all_runs AS (")
		require.Contains(t, q, "FROM runs\n")
		require.Contains(t, q, "FROM open_runs FINAL\n")
		require.Contains(t, q, "AND ended_at IS NULL")
		require.Contains(t, q, "ORDER BY _src ASC, _is_open ASC, _ingested_at DESC\n  LIMIT 1 BY run_id")
		require.NotContains(t, q, "has(sessions.key, ?)")
		require.NotContains(t, q, "has(sessions.id, ?)")
		require.NotContains(t, q, "_v3")
		require.Contains(t, q, "ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id")
		require.Contains(t, q, "SELECT session_key AS key, min(queued_at) AS created_at")
		require.Contains(t, q, "GROUP BY session_key")
		require.Contains(t, q, "ORDER BY created_at DESC, key DESC")
		require.NotContains(t, q, "ilike(")
		require.NotContains(t, q, "HAVING")
		require.Equal(t, strings.Count(q, "?"), len(args))
		require.Equal(t, []any{
			accountID.String(), envID.String(),
			accountID.String(), envID.String(),
			11,
		}, args)
	})

	t.Run("with search and cursor", func(t *testing.T) {
		q, args, err := buildSessionKeysSQL(Scope{
			AccountID: accountID,
			EnvID:     envID,
			Search:    "  org_50%\\x  ",
			Cursor:    cursor,
			Limit:     5,
		})
		require.NoError(t, err)
		require.Contains(t, q, "WHERE ilike(session_key, ?)")
		require.Contains(t, q, "HAVING (created_at < fromUnixTimestamp64Milli(?) OR (created_at = fromUnixTimestamp64Milli(?) AND key < ?))")
		require.Equal(t, strings.Count(q, "?"), len(args))
		require.Equal(t, []any{
			accountID.String(), envID.String(),
			accountID.String(), envID.String(),
			`%org\_50\%\\x%`,
			curAt.UnixMilli(), curAt.UnixMilli(), "user",
			6,
		}, args)
	})
}

func TestBuildSessionsSQL(t *testing.T) {
	accountID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	envID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	from := time.Date(2026, 5, 1, 0, 0, 0, 100000000, time.UTC)
	to := time.Date(2026, 5, 8, 0, 0, 0, 900000000, time.UTC)
	curAt := time.Date(2026, 5, 5, 12, 0, 0, 500000000, time.UTC)
	cursor, err := encodeSessionCursor("u_1", "last_active_at", curAt)
	require.NoError(t, err)

	q, args, err := buildSessionsSQL(Scope{
		AccountID:  accountID,
		EnvID:      envID,
		From:       from,
		To:         to,
		SessionKey: "user",
		SessionID:  "ignored-id",
		Search:     "ali_%",
		Cursor:     cursor,
		Limit:      25,
	})
	require.NoError(t, err)
	require.Contains(t, q, "WITH all_runs AS (")
	require.Contains(t, q, "FROM runs\n")
	require.Contains(t, q, "FROM open_runs FINAL\n")
	require.Equal(t, 2, strings.Count(q, "has(sessions.key, ?)"), "must push has(sessions.key, ?) into both runs and open_runs arms")
	require.NotContains(t, q, "has(sessions.id, ?)", "buildSessionsSQL must not filter by SessionID")
	require.Contains(t, q, "ORDER BY _src ASC, _is_open ASC, _ingested_at DESC\n  LIMIT 1 BY run_id")
	require.NotContains(t, q, "_v3")
	require.Contains(t, q, "ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id")
	require.Contains(t, q, "count() AS run_count")
	require.Contains(t, q, "countIf(status = 'Failed') AS failed_run_count")
	require.Contains(t, q, "max(queued_at) AS last_active_at")
	require.Contains(t, q, "arraySort(groupUniqArray((function_slug, toString(app_id), app_name))) AS functions")
	require.Contains(t, q, "WHERE session_key = ? AND ilike(session_id, ?)")
	require.Contains(t, q, "HAVING (last_active_at < fromUnixTimestamp64Milli(?) OR (last_active_at = fromUnixTimestamp64Milli(?) AND session_id < ?))")
	require.Contains(t, q, "ORDER BY last_active_at DESC, session_id DESC")
	require.Equal(t, strings.Count(q, "?"), len(args))
	require.Equal(t, []any{
		accountID.String(), envID.String(), from.UnixMilli(), to.UnixMilli(), "user",
		accountID.String(), envID.String(), from.UnixMilli(), to.UnixMilli(), "user",
		"user",
		`%ali\_\%%`,
		curAt.UnixMilli(), curAt.UnixMilli(), "u_1",
		26,
	}, args)

	// Missing session key returns InvalidArgumentError.
	_, _, err = buildSessionsSQL(Scope{AccountID: accountID, EnvID: envID, From: from, To: to})
	var iae *InvalidArgumentError
	require.ErrorAs(t, err, &iae)
}

func TestBuildSessionRunsSQL(t *testing.T) {
	accountID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	envID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	from := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 5, 8, 0, 0, 0, 0, time.UTC)
	curAt := time.Date(2026, 5, 4, 8, 30, 0, 777000000, time.UTC)
	cursor, err := encodeSessionCursor("01JXYZ", "queued_at", curAt)
	require.NoError(t, err)

	q, args, err := buildSessionRunsSQL(Scope{
		AccountID:  accountID,
		EnvID:      envID,
		From:       from,
		To:         to,
		SessionKey: "user",
		SessionID:  "u1",
		Cursor:     cursor,
		Limit:      200, // clamped to maxLimit (100) + 1 = 101
	})
	require.NoError(t, err)
	require.Contains(t, q, "triggering_event_name AS event_name")
	require.NotContains(t, q, "json_extract_string")
	require.NotContains(t, q, "_v3")
	require.Equal(t, 2, strings.Count(q, "has(sessions.key, ?)"), "must push has(sessions.key, ?) into both arms")
	require.Equal(t, 2, strings.Count(q, "has(sessions.id, ?)"), "must push has(sessions.id, ?) into both arms for idx_sessions_id_set")
	require.Contains(t, q, "ORDER BY _src ASC, _is_open ASC, _ingested_at DESC\n  LIMIT 1 BY run_id")
	require.Contains(t, q, "ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id")
	require.Contains(t, q, "WHERE session_key = ? AND session_id = ?")
	require.Contains(t, q, "AND (queued_at < fromUnixTimestamp64Milli(?) OR (queued_at = fromUnixTimestamp64Milli(?) AND run_id < ?))")
	require.Contains(t, q, "ORDER BY queued_at DESC, run_id DESC")
	require.Equal(t, strings.Count(q, "?"), len(args))
	require.Equal(t, []any{
		accountID.String(), envID.String(), from.UnixMilli(), to.UnixMilli(), "user", "u1",
		accountID.String(), envID.String(), from.UnixMilli(), to.UnixMilli(), "user", "u1",
		"user", "u1",
		curAt.UnixMilli(), curAt.UnixMilli(), "01JXYZ",
		maxLimit + 1,
	}, args)

	// Missing key or id returns InvalidArgumentError.
	_, _, err = buildSessionRunsSQL(Scope{AccountID: accountID, EnvID: envID, SessionKey: "user"})
	var iae *InvalidArgumentError
	require.ErrorAs(t, err, &iae)
}

func TestBuildSessionRunsCountSQL(t *testing.T) {
	accountID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	envID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	from := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 5, 8, 0, 0, 0, 0, time.UTC)

	q, args, err := buildSessionRunsCountSQL(Scope{
		AccountID:  accountID,
		EnvID:      envID,
		From:       from,
		To:         to,
		SessionKey: "user",
		SessionID:  "u1",
		Cursor:     "ignored",
		Limit:      5,
	})
	require.NoError(t, err)
	require.Contains(t, q, "SELECT count() AS total_count")
	require.Equal(t, 2, strings.Count(q, "has(sessions.key, ?)"), "must push has(sessions.key, ?) into both arms")
	require.Equal(t, 2, strings.Count(q, "has(sessions.id, ?)"), "must push has(sessions.id, ?) into both arms for idx_sessions_id_set")
	require.Contains(t, q, "ORDER BY _src ASC, _is_open ASC, _ingested_at DESC\n  LIMIT 1 BY run_id")
	require.Contains(t, q, "ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id")
	require.Contains(t, q, "WHERE session_key = ? AND session_id = ?")
	require.NotContains(t, q, "LIMIT ?")
	require.NotContains(t, q, "_v3")
	require.Equal(t, strings.Count(q, "?"), len(args))
	require.Equal(t, []any{
		accountID.String(), envID.String(), from.UnixMilli(), to.UnixMilli(), "user", "u1",
		accountID.String(), envID.String(), from.UnixMilli(), to.UnixMilli(), "user", "u1",
		"user", "u1",
	}, args)

	_, _, err = buildSessionRunsCountSQL(Scope{AccountID: accountID, EnvID: envID, SessionID: "u1"})
	var iae *InvalidArgumentError
	require.ErrorAs(t, err, &iae)
}

func TestSessionGroupFailureRate(t *testing.T) {
	require.Equal(t, 0.0, SessionGroup{RunCount: 0, FailedRunCount: 0}.FailureRate())
	require.Equal(t, 0.0, SessionGroup{RunCount: -1, FailedRunCount: 1}.FailureRate())
	require.Equal(t, 0.0, SessionGroup{RunCount: 5, FailedRunCount: 0}.FailureRate())
	require.InDelta(t, 0.5, SessionGroup{RunCount: 4, FailedRunCount: 2}.FailureRate(), 1e-9)
	require.InDelta(t, 1.0, SessionGroup{RunCount: 3, FailedRunCount: 3}.FailureRate(), 1e-9)
}

func TestResolveSessionTimeRange(t *testing.T) {
	now := time.Now().UTC()

	from, until, err := ResolveSessionTimeRange(time.Time{}, time.Time{})
	require.NoError(t, err)
	require.WithinDuration(t, now, until, time.Minute)
	require.Equal(t, defaultSessionWindow, until.Sub(from))

	from, until, err = ResolveSessionTimeRange(now.Add(-time.Hour), time.Time{})
	require.NoError(t, err)
	require.Equal(t, now.Add(-time.Hour), from)
	require.WithinDuration(t, now, until, time.Minute)

	from, until, err = ResolveSessionTimeRange(time.Time{}, now)
	require.NoError(t, err)
	require.Equal(t, now.Add(-defaultSessionWindow), from)
	require.Equal(t, now, until)

	_, _, err = ResolveSessionTimeRange(now, now)
	var iae *InvalidArgumentError
	require.ErrorAs(t, err, &iae)

	_, _, err = ResolveSessionTimeRange(now.Add(time.Minute), now)
	iae = nil
	require.ErrorAs(t, err, &iae)
}

func TestListSessionKeys_ScanAndPagination(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	t1 := time.Date(2026, 5, 3, 10, 0, 0, 100000000, time.UTC)
	t2 := time.Date(2026, 5, 2, 10, 0, 0, 200000000, time.UTC)
	t3 := time.Date(2026, 5, 1, 10, 0, 0, 300000000, time.UTC)

	conn := &mockConn{
		queryFn: func(context.Context, string, ...any) (driver.Rows, error) {
			return &mockRows{
				columns: []string{"key", "created_at"},
				colTypes: []driver.ColumnType{
					mockColumnType{name: "key", dbType: "String", scanType: reflect.TypeOf("")},
					mockColumnType{name: "created_at", dbType: "DateTime64(3)", scanType: reflect.TypeOf(time.Time{})},
				},
				// Return limit+1 rows (3 rows for limit=2) to trigger HasMore=true.
				rows: [][]any{
					{"key-2", t1},
					{"key-1", t2},
					{"key-0", t3},
				},
			}, nil
		},
	}

	res, err := ListSessionKeys(context.Background(), conn, accountID, envID, SessionKeysOpts{Limit: 2})
	require.NoError(t, err)
	require.True(t, res.HasMore)
	require.Len(t, res.Keys, 2)
	require.Equal(t, "key-2", res.Keys[0].Key)
	require.Equal(t, t1, res.Keys[0].CreatedAt)
	require.Equal(t, "key-1", res.Keys[1].Key)
	require.Equal(t, t2, res.Keys[1].CreatedAt)

	// Cursor from page 1 decodes cleanly for page 2.
	decoded, err := decodeSessionCursor(res.Keys[1].Cursor, "created_at")
	require.NoError(t, err)
	require.Equal(t, "key-1", decoded.id)
	require.Equal(t, t2, decoded.at)
}

func TestListSessions_ScanTuplesAndValidation(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	appID1, appID2 := uuid.New(), uuid.New()
	lastActive := time.Date(2026, 5, 3, 15, 0, 0, 500000000, time.UTC)

	t.Run("missing key returns InvalidArgumentError", func(t *testing.T) {
		conn := &mockConn{}
		_, err := ListSessions(context.Background(), conn, accountID, envID, SessionsOpts{})
		var iae *InvalidArgumentError
		require.ErrorAs(t, err, &iae)
		require.Equal(t, 0, conn.calls)
	})

	t.Run("scans ClickHouse UInt64 counts and Array(Tuple(String, String, String))", func(t *testing.T) {
		conn := &mockConn{
			queryFn: func(context.Context, string, ...any) (driver.Rows, error) {
				return &mockRows{
					columns: []string{"session_id", "run_count", "failed_run_count", "last_active_at", "functions"},
					colTypes: []driver.ColumnType{
						mockColumnType{name: "session_id", dbType: "String", scanType: reflect.TypeOf("")},
						mockColumnType{name: "run_count", dbType: "UInt64", scanType: reflect.TypeOf(uint64(0))},
						mockColumnType{name: "failed_run_count", dbType: "UInt64", scanType: reflect.TypeOf(uint64(0))},
						mockColumnType{name: "last_active_at", dbType: "DateTime64(3)", scanType: reflect.TypeOf(time.Time{})},
						mockColumnType{name: "functions", dbType: "Array(Tuple(String, String, String))", scanType: reflect.TypeOf([][]any(nil))},
					},
					rows: [][]any{
						{
							"u1",
							uint64(4),
							uint64(1),
							lastActive,
							[][]any{
								{"fn-a", appID1.String(), "app-one"},
								{"fn-b", appID2.String(), "app-two"},
							},
						},
					},
				}, nil
			},
		}

		res, err := ListSessions(context.Background(), conn, accountID, envID, SessionsOpts{
			Key:      "user",
			IDSearch: "u",
			From:     lastActive.Add(-time.Hour),
			Until:    lastActive.Add(time.Hour),
			Limit:    10,
		})
		require.NoError(t, err)
		require.False(t, res.HasMore)
		require.Len(t, res.Sessions, 1)

		g := res.Sessions[0]
		require.Equal(t, "u1", g.ID)
		require.Equal(t, 4, g.RunCount)
		require.Equal(t, 1, g.FailedRunCount)
		require.InDelta(t, 0.25, g.FailureRate(), 1e-9)
		require.Equal(t, lastActive, g.LastActiveAt)
		require.Equal(t, []FunctionRef{
			{Slug: "fn-a", AppID: appID1, AppName: "app-one"},
			{Slug: "fn-b", AppID: appID2, AppName: "app-two"},
		}, g.Functions)

		decoded, err := decodeSessionCursor(g.Cursor, "last_active_at")
		require.NoError(t, err)
		require.Equal(t, "u1", decoded.id)
		require.Equal(t, lastActive, decoded.at)
	})
}

func TestListSessionRuns_ScanAndStatuses(t *testing.T) {
	accountID, envID, appID := uuid.New(), uuid.New(), uuid.New()
	queued1 := time.Date(2026, 5, 3, 12, 0, 0, 100000000, time.UTC)
	started1 := queued1.Add(100 * time.Millisecond)
	ended1 := queued1.Add(time.Second)
	queued2 := queued1.Add(time.Minute)

	t.Run("missing key or id returns InvalidArgumentError", func(t *testing.T) {
		conn := &mockConn{}
		_, err := ListSessionRuns(context.Background(), conn, accountID, envID, SessionRunsOpts{Key: "user"})
		var iae *InvalidArgumentError
		require.ErrorAs(t, err, &iae)
		require.Equal(t, 0, conn.calls)
	})

	t.Run("scans closed and open runs with native ClickHouse types", func(t *testing.T) {
		conn := &mockConn{
			queryFn: func(context.Context, string, ...any) (driver.Rows, error) {
				return &mockRows{
					columns: []string{
						"run_id", "app_id", "app_name", "function_slug",
						"status", "queued_at", "started_at", "ended_at", "event_name",
					},
					colTypes: []driver.ColumnType{
						mockColumnType{name: "run_id", dbType: "String", scanType: reflect.TypeOf("")},
						mockColumnType{name: "app_id", dbType: "UUID", scanType: reflect.TypeOf(uuid.UUID{})},
						mockColumnType{name: "app_name", dbType: "String", scanType: reflect.TypeOf("")},
						mockColumnType{name: "function_slug", dbType: "String", scanType: reflect.TypeOf("")},
						mockColumnType{name: "status", dbType: "LowCardinality(String)", scanType: reflect.TypeOf("")},
						mockColumnType{name: "queued_at", dbType: "DateTime64(3)", scanType: reflect.TypeOf(time.Time{})},
						mockColumnType{name: "started_at", dbType: "Nullable(DateTime64(3))", nullable: true, scanType: reflect.TypeOf((*time.Time)(nil))},
						mockColumnType{name: "ended_at", dbType: "Nullable(DateTime64(3))", nullable: true, scanType: reflect.TypeOf((*time.Time)(nil))},
						mockColumnType{name: "event_name", dbType: "String", scanType: reflect.TypeOf("")},
					},
					rows: [][]any{
						{"r2", appID, "my-app", "fn-a", "Running", queued2, nil, nil, "orders/updated"},
						{"r1", appID, "my-app", "fn-a", "Completed", queued1, started1, ended1, "orders/created"},
					},
				}, nil
			},
		}

		res, err := ListSessionRuns(context.Background(), conn, accountID, envID, SessionRunsOpts{
			Key:   "user",
			ID:    "u1",
			From:  queued1.Add(-time.Hour),
			Until: queued2.Add(time.Hour),
			Limit: 10,
		})
		require.NoError(t, err)
		require.False(t, res.HasMore)
		require.Len(t, res.Runs, 2)

		running := res.Runs[0]
		require.Equal(t, "r2", running.RunID)
		require.Equal(t, FunctionRef{Slug: "fn-a", AppID: appID, AppName: "my-app"}, running.Function)
		require.Equal(t, "orders/updated", running.EventName)
		require.Equal(t, enums.RunStatusRunning, running.Status)
		require.Equal(t, queued2, running.QueuedAt)
		require.True(t, running.StartedAt.IsZero())
		require.True(t, running.EndedAt.IsZero())

		completed := res.Runs[1]
		require.Equal(t, "r1", completed.RunID)
		require.Equal(t, enums.RunStatusCompleted, completed.Status)
		require.Equal(t, "orders/created", completed.EventName)
		require.Equal(t, started1, completed.StartedAt)
		require.Equal(t, ended1, completed.EndedAt)

		decoded, err := decodeSessionCursor(completed.Cursor, "queued_at")
		require.NoError(t, err)
		require.Equal(t, "r1", decoded.id)
		require.Equal(t, queued1, decoded.at)
	})
}

func TestCountSessionRuns(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	now := time.Now().UTC()

	t.Run("missing key or id returns InvalidArgumentError", func(t *testing.T) {
		conn := &mockConn{}
		_, err := CountSessionRuns(context.Background(), conn, accountID, envID, SessionRunsOpts{Key: "user"})
		var iae *InvalidArgumentError
		require.ErrorAs(t, err, &iae)
		require.Equal(t, 0, conn.calls)
	})

	t.Run("returns UInt64 count as int", func(t *testing.T) {
		conn := &mockConn{
			queryFn: func(context.Context, string, ...any) (driver.Rows, error) {
				return &mockRows{
					columns: []string{"total_count"},
					colTypes: []driver.ColumnType{
						mockColumnType{name: "total_count", dbType: "UInt64", scanType: reflect.TypeOf(uint64(0))},
					},
					rows: [][]any{{uint64(42)}},
				}, nil
			},
		}

		count, err := CountSessionRuns(context.Background(), conn, accountID, envID, SessionRunsOpts{
			Key:   "user",
			ID:    "u1",
			From:  now.Add(-time.Hour),
			Until: now,
		})
		require.NoError(t, err)
		require.Equal(t, 42, count)
	})

	t.Run("unexpected row count returns error", func(t *testing.T) {
		conn := &mockConn{
			queryFn: func(context.Context, string, ...any) (driver.Rows, error) {
				return &mockRows{columns: []string{"total_count"}}, nil
			},
		}
		_, err := CountSessionRuns(context.Background(), conn, accountID, envID, SessionRunsOpts{
			Key: "user", ID: "u1", From: now.Add(-time.Hour), Until: now,
		})
		require.ErrorContains(t, err, "expected 1 row, got 0")
	})
}

func TestScanHelpers(t *testing.T) {
	id := uuid.New()

	t.Run("asUUID accepts uuid.UUID, string, and bytes", func(t *testing.T) {
		got, err := asUUID(id, "app_id")
		require.NoError(t, err)
		require.Equal(t, id, got)

		got, err = asUUID(id.String(), "app_id")
		require.NoError(t, err)
		require.Equal(t, id, got)

		b, _ := id.MarshalBinary()
		got, err = asUUID(b, "app_id")
		require.NoError(t, err)
		require.Equal(t, id, got)

		_, err = asUUID("not-a-uuid", "app_id")
		require.Error(t, err)
	})

	t.Run("asFunctionRefs accepts named maps and [][]string too", func(t *testing.T) {
		refs, err := asFunctionRefs([]map[string]any{
			{"function_slug": "fn-a", "app_id": id.String(), "app_name": "app"},
		})
		require.NoError(t, err)
		require.Equal(t, []FunctionRef{{Slug: "fn-a", AppID: id, AppName: "app"}}, refs)

		refs, err = asFunctionRefs([][]string{{"fn-b", id.String(), "app2"}})
		require.NoError(t, err)
		require.Equal(t, []FunctionRef{{Slug: "fn-b", AppID: id, AppName: "app2"}}, refs)

		refs, err = asFunctionRefs(nil)
		require.NoError(t, err)
		require.Nil(t, refs)

		_, err = asFunctionRefs([][]any{{"only-two", id.String()}})
		require.Error(t, err)
	})

	t.Run("asInt64 handles signed/unsigned and overflow", func(t *testing.T) {
		n, err := asInt64(uint64(7), "c")
		require.NoError(t, err)
		require.Equal(t, int64(7), n)

		n, err = asInt64(int32(3), "c")
		require.NoError(t, err)
		require.Equal(t, int64(3), n)

		_, err = asInt64(^uint64(0), "c")
		require.ErrorContains(t, err, "overflows int64")
	})
}

func TestSessionHelpersGuardNilResult(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	now := time.Now().UTC()
	conn := &mockConn{}

	orig := registry
	registry = map[string]registryEntry{}
	t.Cleanup(func() { registry = orig })

	_, err := ListSessionKeys(context.Background(), conn, accountID, envID, SessionKeysOpts{})
	require.ErrorContains(t, err, "not registered")

	_, err = ListSessions(context.Background(), conn, accountID, envID, SessionsOpts{
		Key: "user", From: now.Add(-time.Hour), Until: now,
	})
	require.ErrorContains(t, err, "not registered")

	_, err = ListSessionRuns(context.Background(), conn, accountID, envID, SessionRunsOpts{
		Key: "user", ID: "u1", From: now.Add(-time.Hour), Until: now,
	})
	require.ErrorContains(t, err, "not registered")

	_, err = CountSessionRuns(context.Background(), conn, accountID, envID, SessionRunsOpts{
		Key: "user", ID: "u1", From: now.Add(-time.Hour), Until: now,
	})
	require.ErrorContains(t, err, "not registered")
}
