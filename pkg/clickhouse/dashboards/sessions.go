// sessions.go holds the Sessions domain's query-key registry entries —
// the first registrants in this package (see registry.go for the shared
// machinery). Sessions groups runs by the (key, id) pairs a triggering
// event tagged them with (pkg/event.Sessions), stored on the ClickHouse
// tracing v3 `runs` and `open_runs` tables as `sessions Nested(key String,
// id String)`.
//
// Closed runs live in `runs` (MergeTree, immutable, no FINAL needed) and
// in-flight runs live in `open_runs` (ReplacingMergeTree(version),
// queried with `FINAL WHERE ended_at IS NULL`). Each query unions both arms
// into an `all_runs` CTE and expands session tags with ClickHouse's
// `ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id`, which
// both fans out one row per (key, id) pair and drops runs with an empty
// sessions array.
package dashboards

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
)

const (
	KeySessionKeys      = "session_keys"
	KeySessions         = "sessions"
	KeySessionRuns      = "session_runs"
	KeySessionRunsCount = "session_runs_count"
)

// defaultSessionWindow matches the default window for ListSessions and
// ListSessionRuns when the caller specifies no time range — both GQL
// (pkg/coreapi/graph/resolvers/sessions.go) and REST
// (pkg/api/v2/endpoints_sessions.go) callers rely on this default.
const defaultSessionWindow = 7 * 24 * time.Hour

// allRunsCTE returns the `WITH all_runs AS (...)` prefix combining closed runs
// from `runs` with still-open runs from `open_runs FINAL WHERE ended_at IS NULL`,
// deduplicated per `run_id` (preferring closed `runs` over `open_runs`, non-null
// `ended_at`, and latest `ingested_at`).
//
// When timeBounded is true, queued_at is filtered inside each UNION ALL arm
// using millisecond-precision Unix timestamps (fromUnixTimestamp64Milli(?)),
// avoiding clickhouse-go/v2's positional time.Time second truncation while
// allowing partition and minmax index pruning on both tables.
//
// When sessionKey / sessionID are non-empty, `has(sessions.key, ?)` /
// `has(sessions.id, ?)` are pushed into both arms so ClickHouse can prune
// granules using `idx_sessions_id` before expanding `sessions` with
// ARRAY JOIN.
func allRunsCTE(cols string, scope Scope, timeBounded bool, sessionKey, sessionID string, args *[]any) string {
	accountID := scope.AccountID.String()
	envID := scope.EnvID.String()

	buildArmWhere := func(openArm bool) string {
		where := []string{"account_id = ?", "env_id = ?"}
		*args = append(*args, accountID, envID)
		if timeBounded {
			where = append(where, "queued_at BETWEEN fromUnixTimestamp64Milli(?) AND fromUnixTimestamp64Milli(?)")
			*args = append(*args, scope.From.UnixMilli(), scope.To.UnixMilli())
		}
		if sessionKey != "" {
			where = append(where, "has(sessions.key, ?)")
			*args = append(*args, sessionKey)
		}
		if sessionID != "" {
			where = append(where, "has(sessions.id, ?)")
			*args = append(*args, sessionID)
		}
		if openArm {
			where = append(where, "ended_at IS NULL")
		}
		return strings.Join(where, " AND ")
	}

	closedWhere := buildArmWhere(false)
	openWhere := buildArmWhere(true)

	return fmt.Sprintf(`WITH all_runs AS (
  SELECT %s
  FROM (
    SELECT %s, toUInt8(0) AS _src, toUInt8(isNull(ended_at)) AS _is_open, ingested_at AS _ingested_at
    FROM runs
    WHERE %s
    UNION ALL
    SELECT %s, toUInt8(1) AS _src, toUInt8(isNull(ended_at)) AS _is_open, ingested_at AS _ingested_at
    FROM open_runs FINAL
    WHERE %s
  )
  ORDER BY _src ASC, _is_open ASC, _ingested_at DESC
  LIMIT 1 BY run_id
)`, cols, cols, closedWhere, cols, openWhere)
}

// escapeLikeSearch escapes a caller-supplied search string for embedding
// inside a ClickHouse `ilike(col, ?)` pattern, where `\` is the escape
// character by default.
func escapeLikeSearch(search string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(search)
}

// buildSessionKeysSQL lists every distinct session key observed, with its
// earliest-seen run's queued_at as created_at. It is deliberately not time
// bounded so created_at stays "first seen" and keys without recent runs remain
// discoverable.
func buildSessionKeysSQL(scope Scope) (string, []any, error) {
	var args []any
	query := allRunsCTE("run_id, queued_at, sessions.key, sessions.id", scope, false, "", "", &args)

	where := ""
	if search := escapeLikeSearch(strings.TrimSpace(scope.Search)); search != "" {
		where = "\nWHERE ilike(session_key, ?)"
		args = append(args, "%"+search+"%")
	}

	having := ""
	if scope.Cursor != "" {
		cur, err := decodeSessionCursor(scope.Cursor, "created_at")
		if err != nil {
			return "", nil, err
		}
		curMs := cur.at.UnixMilli()
		having = "\nHAVING (created_at < fromUnixTimestamp64Milli(?) OR (created_at = fromUnixTimestamp64Milli(?) AND key < ?))"
		args = append(args, curMs, curMs, cur.id)
	}

	query += fmt.Sprintf(`
SELECT session_key AS key, min(queued_at) AS created_at
FROM all_runs
ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id%s
GROUP BY session_key%s
ORDER BY created_at DESC, key DESC
LIMIT ?`, where, having)
	args = append(args, resolveLimit(scope.Limit)+1)

	return query, args, nil
}

// buildSessionsSQL groups one session key's runs by session id: run counts,
// failure rate inputs, last activity, and every distinct (function, app) pair
// a run in that group belongs to.
func buildSessionsSQL(scope Scope) (string, []any, error) {
	if scope.SessionKey == "" {
		return "", nil, invalidArgumentf("session key is required")
	}

	var args []any
	query := allRunsCTE(
		"run_id, app_id, app_name, function_slug, status, queued_at, sessions.key, sessions.id",
		scope, true, scope.SessionKey, "", &args,
	)

	where := "\nWHERE session_key = ?"
	args = append(args, scope.SessionKey)
	if search := escapeLikeSearch(strings.TrimSpace(scope.Search)); search != "" {
		where += " AND ilike(session_id, ?)"
		args = append(args, "%"+search+"%")
	}

	having := ""
	if scope.Cursor != "" {
		cur, err := decodeSessionCursor(scope.Cursor, "last_active_at")
		if err != nil {
			return "", nil, err
		}
		curMs := cur.at.UnixMilli()
		having = "\nHAVING (last_active_at < fromUnixTimestamp64Milli(?) OR (last_active_at = fromUnixTimestamp64Milli(?) AND session_id < ?))"
		args = append(args, curMs, curMs, cur.id)
	}

	query += fmt.Sprintf(`
SELECT
  session_id,
  count() AS run_count,
  countIf(status = 'Failed') AS failed_run_count,
  max(queued_at) AS last_active_at,
  arraySort(groupUniqArray((function_slug, toString(app_id), app_name))) AS functions
FROM all_runs
ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id%s
GROUP BY session_id%s
ORDER BY last_active_at DESC, session_id DESC
LIMIT ?`, where, having)
	args = append(args, resolveLimit(scope.Limit)+1)

	return query, args, nil
}

// buildSessionRunsSQL lists the individual runs carrying one (key, id) session
// pair, reading triggering_event_name directly from runs/open_runs.
func buildSessionRunsSQL(scope Scope) (string, []any, error) {
	if scope.SessionKey == "" || scope.SessionID == "" {
		return "", nil, invalidArgumentf("session key and session id are required")
	}

	var args []any
	query := allRunsCTE(
		"run_id, app_id, app_name, function_slug, status, queued_at, started_at, ended_at, triggering_event_name, sessions.key, sessions.id",
		scope, true, scope.SessionKey, scope.SessionID, &args,
	)

	where := "\nWHERE session_key = ? AND session_id = ?"
	args = append(args, scope.SessionKey, scope.SessionID)

	if scope.Cursor != "" {
		cur, err := decodeSessionCursor(scope.Cursor, "queued_at")
		if err != nil {
			return "", nil, err
		}
		curMs := cur.at.UnixMilli()
		where += "\n  AND (queued_at < fromUnixTimestamp64Milli(?) OR (queued_at = fromUnixTimestamp64Milli(?) AND run_id < ?))"
		args = append(args, curMs, curMs, cur.id)
	}

	query += fmt.Sprintf(`
SELECT
  run_id, app_id, app_name, function_slug, status, queued_at, started_at, ended_at,
  triggering_event_name AS event_name
FROM all_runs
ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id%s
ORDER BY queued_at DESC, run_id DESC
LIMIT ?`, where)
	args = append(args, resolveLimit(scope.Limit)+1)

	return query, args, nil
}

// buildSessionRunsCountSQL counts every run carrying one (key, id) session
// pair in the time range, ignoring Cursor/Limit so it reflects the session's
// total rather than what remains after the current page.
func buildSessionRunsCountSQL(scope Scope) (string, []any, error) {
	if scope.SessionKey == "" || scope.SessionID == "" {
		return "", nil, invalidArgumentf("session key and session id are required")
	}

	var args []any
	query := allRunsCTE("run_id, queued_at, sessions.key, sessions.id", scope, true, scope.SessionKey, scope.SessionID, &args)
	query += `
SELECT count() AS total_count
FROM all_runs
ARRAY JOIN sessions.key AS session_key, sessions.id AS session_id
WHERE session_key = ? AND session_id = ?`
	args = append(args, scope.SessionKey, scope.SessionID)

	return query, args, nil
}

type sessionCursor struct {
	at time.Time
	id string
}

// decodeSessionCursor decodes a request cursor into the keyset predicate each
// builder appends, keyed on field (e.g. "last_active_at"), with the row/group
// identifier as the final tiebreak. Reuses cqrs.TracePageCursor. Returns
// nil, nil for the first page (no cursor). A cursor that decodes but isn't
// keyed on field is an *InvalidArgumentError, not a silent restart at page 1.
func decodeSessionCursor(cursorStr, field string) (*sessionCursor, error) {
	if cursorStr == "" {
		return nil, nil
	}
	cur := &cqrs.TracePageCursor{}
	if err := cur.Decode(cursorStr); err != nil {
		return nil, invalidArgumentf("invalid cursor")
	}
	tc := cur.Find(field)
	if tc == nil || cur.ID == "" {
		return nil, invalidArgumentf("invalid cursor: not a cursor for this listing")
	}
	return &sessionCursor{at: time.UnixMilli(tc.Value).UTC(), id: cur.ID}, nil
}

// encodeSessionCursor builds one response row's cursor, matching
// decodeSessionCursor's shape exactly.
func encodeSessionCursor(id, field string, at time.Time) (string, error) {
	c := cqrs.TracePageCursor{
		ID: id,
		Cursors: map[string]cqrs.TraceCursor{
			field: {Field: field, Value: at.UnixMilli()},
		},
	}
	return c.Encode()
}

// ResolveSessionTimeRange is the time-range defaulting rule every Sessions
// caller (REST and GQL) shares: a zero until means now, a zero from means
// defaultSessionWindow before until (so no range at all is the last 7 days).
// The resolved range must satisfy from < until, else it returns an
// *InvalidArgumentError.
func ResolveSessionTimeRange(from, until time.Time) (time.Time, time.Time, error) {
	if until.IsZero() {
		until = time.Now().UTC()
	}
	if from.IsZero() {
		from = until.Add(-defaultSessionWindow)
	}
	if !from.Before(until) {
		return time.Time{}, time.Time{}, invalidArgumentf(
			"invalid time range: from (%s) must be before until (%s)",
			from.Format(time.RFC3339), until.Format(time.RFC3339),
		)
	}
	return from, until, nil
}

// SessionKey is one distinct session key observed in the environment.
type SessionKey struct {
	Key       string
	CreatedAt time.Time
	Cursor    string
}

// SessionKeysOpts are ListSessionKeys' caller-provided parameters.
type SessionKeysOpts struct {
	Search string
	Cursor string
	Limit  int
}

// SessionKeysResult is ListSessionKeys' output.
type SessionKeysResult struct {
	Keys    []SessionKey
	HasMore bool
}

// ListSessionKeys lists every distinct session key observed in
// (accountID, envID), most-recently-first-seen first.
func ListSessionKeys(ctx context.Context, conn driver.Conn, accountID, envID uuid.UUID, opts SessionKeysOpts) (*SessionKeysResult, error) {
	scope := Scope{AccountID: accountID, EnvID: envID, Search: opts.Search, Cursor: opts.Cursor, Limit: opts.Limit}
	result, err := Get(ctx, conn, scope, KeySessionKeys)
	if err != nil {
		return nil, fmt.Errorf("dashboard: listing session keys: %w", err)
	}
	if result == nil {
		return nil, fmt.Errorf("dashboard: listing session keys: query key %q not registered", KeySessionKeys)
	}

	limit := resolveLimit(opts.Limit)
	idx := columnIndex(result.Columns)
	keys := make([]SessionKey, 0, len(result.Rows))
	for _, row := range result.Rows {
		key, err := asString(col(row, idx, "key"), "key")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		createdAt, err := asTime(col(row, idx, "created_at"), "created_at")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		cursor, err := encodeSessionCursor(key, "created_at", createdAt)
		if err != nil {
			return nil, fmt.Errorf("dashboard: encoding session key cursor: %w", err)
		}
		keys = append(keys, SessionKey{Key: key, CreatedAt: createdAt, Cursor: cursor})
	}

	hasMore := len(keys) > limit
	if hasMore {
		keys = keys[:limit]
	}
	return &SessionKeysResult{Keys: keys, HasMore: hasMore}, nil
}

// FunctionRef identifies one function/app pair a session's runs belong to.
type FunctionRef struct {
	Slug    string
	AppID   uuid.UUID
	AppName string
}

// SessionGroup is one session id's aggregate view within a session key.
type SessionGroup struct {
	ID             string
	RunCount       int
	FailedRunCount int
	LastActiveAt   time.Time
	Functions      []FunctionRef
	Cursor         string
}

// FailureRate returns the fraction (0-1) of this group's runs that failed,
// or 0 for a group with no runs.
func (g SessionGroup) FailureRate() float64 {
	if g.RunCount <= 0 {
		return 0
	}
	return float64(g.FailedRunCount) / float64(g.RunCount)
}

// SessionsOpts are ListSessions' caller-provided parameters. A zero
// From/Until is defaulted by ResolveSessionTimeRange.
type SessionsOpts struct {
	Key      string
	IDSearch string
	From     time.Time
	Until    time.Time
	Cursor   string
	Limit    int
}

// SessionsResult is ListSessions' output.
type SessionsResult struct {
	Sessions []SessionGroup
	HasMore  bool
}

// ListSessions lists the session groups (one per session id) observed under
// one session key, most-recently-active first.
func ListSessions(ctx context.Context, conn driver.Conn, accountID, envID uuid.UUID, opts SessionsOpts) (*SessionsResult, error) {
	if opts.Key == "" {
		return nil, invalidArgumentf("session key is required")
	}
	from, until, err := ResolveSessionTimeRange(opts.From, opts.Until)
	if err != nil {
		return nil, fmt.Errorf("dashboard: %w", err)
	}

	scope := Scope{
		AccountID: accountID, EnvID: envID,
		From: from, To: until,
		SessionKey: opts.Key, Search: opts.IDSearch,
		Cursor: opts.Cursor, Limit: opts.Limit,
	}
	result, err := Get(ctx, conn, scope, KeySessions)
	if err != nil {
		return nil, fmt.Errorf("dashboard: listing sessions: %w", err)
	}
	if result == nil {
		return nil, fmt.Errorf("dashboard: listing sessions: query key %q not registered", KeySessions)
	}

	limit := resolveLimit(opts.Limit)
	idx := columnIndex(result.Columns)
	groups := make([]SessionGroup, 0, len(result.Rows))
	for _, row := range result.Rows {
		id, err := asString(col(row, idx, "session_id"), "session_id")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		runCount, err := asInt64(col(row, idx, "run_count"), "run_count")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		failedRunCount, err := asInt64(col(row, idx, "failed_run_count"), "failed_run_count")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		lastActiveAt, err := asTime(col(row, idx, "last_active_at"), "last_active_at")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		functions, err := asFunctionRefs(col(row, idx, "functions"))
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		cursor, err := encodeSessionCursor(id, "last_active_at", lastActiveAt)
		if err != nil {
			return nil, fmt.Errorf("dashboard: encoding session cursor: %w", err)
		}

		groups = append(groups, SessionGroup{
			ID:             id,
			RunCount:       int(runCount),
			FailedRunCount: int(failedRunCount),
			LastActiveAt:   lastActiveAt,
			Functions:      functions,
			Cursor:         cursor,
		})
	}

	hasMore := len(groups) > limit
	if hasMore {
		groups = groups[:limit]
	}
	return &SessionsResult{Sessions: groups, HasMore: hasMore}, nil
}

// SessionRun is one run carrying a specific (key, id) session pair.
type SessionRun struct {
	RunID     string
	Function  FunctionRef
	EventName string
	Status    enums.RunStatus
	QueuedAt  time.Time
	StartedAt time.Time
	EndedAt   time.Time
	Cursor    string
}

// SessionRunsOpts are ListSessionRuns' caller-provided parameters.
type SessionRunsOpts struct {
	Key    string
	ID     string
	From   time.Time
	Until  time.Time
	Cursor string
	Limit  int
}

// SessionRunsResult is ListSessionRuns' output.
type SessionRunsResult struct {
	Runs    []SessionRun
	HasMore bool
}

// ListSessionRuns lists the individual runs carrying one (key, id) session
// pair, most-recently-queued first.
func ListSessionRuns(ctx context.Context, conn driver.Conn, accountID, envID uuid.UUID, opts SessionRunsOpts) (*SessionRunsResult, error) {
	if opts.Key == "" || opts.ID == "" {
		return nil, invalidArgumentf("session key and session id are required")
	}
	from, until, err := ResolveSessionTimeRange(opts.From, opts.Until)
	if err != nil {
		return nil, fmt.Errorf("dashboard: %w", err)
	}

	scope := Scope{
		AccountID: accountID, EnvID: envID,
		From: from, To: until,
		SessionKey: opts.Key, SessionID: opts.ID,
		Cursor: opts.Cursor, Limit: opts.Limit,
	}
	result, err := Get(ctx, conn, scope, KeySessionRuns)
	if err != nil {
		return nil, fmt.Errorf("dashboard: listing session runs: %w", err)
	}
	if result == nil {
		return nil, fmt.Errorf("dashboard: listing session runs: query key %q not registered", KeySessionRuns)
	}

	limit := resolveLimit(opts.Limit)
	idx := columnIndex(result.Columns)
	runs := make([]SessionRun, 0, len(result.Rows))
	for _, row := range result.Rows {
		run, err := parseSessionRunRow(row, idx)
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		runs = append(runs, run)
	}

	hasMore := len(runs) > limit
	if hasMore {
		runs = runs[:limit]
	}
	return &SessionRunsResult{Runs: runs, HasMore: hasMore}, nil
}

// CountSessionRuns returns the total number of runs ListSessionRuns would page
// through for opts, ignoring opts.Cursor/opts.Limit.
func CountSessionRuns(ctx context.Context, conn driver.Conn, accountID, envID uuid.UUID, opts SessionRunsOpts) (int, error) {
	if opts.Key == "" || opts.ID == "" {
		return 0, invalidArgumentf("session key and session id are required")
	}
	from, until, err := ResolveSessionTimeRange(opts.From, opts.Until)
	if err != nil {
		return 0, fmt.Errorf("dashboard: %w", err)
	}

	scope := Scope{
		AccountID: accountID, EnvID: envID,
		From: from, To: until,
		SessionKey: opts.Key, SessionID: opts.ID,
	}
	result, err := Get(ctx, conn, scope, KeySessionRunsCount)
	if err != nil {
		return 0, fmt.Errorf("dashboard: counting session runs: %w", err)
	}
	if result == nil {
		return 0, fmt.Errorf("dashboard: counting session runs: query key %q not registered", KeySessionRunsCount)
	}
	if len(result.Rows) != 1 {
		return 0, fmt.Errorf("dashboard: counting session runs: expected 1 row, got %d", len(result.Rows))
	}
	count, err := asInt64(col(result.Rows[0], columnIndex(result.Columns), "total_count"), "total_count")
	if err != nil {
		return 0, fmt.Errorf("dashboard: %w", err)
	}
	return int(count), nil
}

func parseSessionRunRow(row []any, idx map[string]int) (SessionRun, error) {
	runID, err := asString(col(row, idx, "run_id"), "run_id")
	if err != nil {
		return SessionRun{}, err
	}
	appID, err := asUUID(col(row, idx, "app_id"), "app_id")
	if err != nil {
		return SessionRun{}, err
	}
	appName, err := asString(col(row, idx, "app_name"), "app_name")
	if err != nil {
		return SessionRun{}, err
	}
	functionSlug, err := asString(col(row, idx, "function_slug"), "function_slug")
	if err != nil {
		return SessionRun{}, err
	}
	statusStr, err := asString(col(row, idx, "status"), "status")
	if err != nil {
		return SessionRun{}, err
	}
	runStatus := enums.RunStatusUnknown
	if statusStr != "" {
		if stepStatus, err := enums.StepStatusString(statusStr); err == nil {
			runStatus = enums.StepStatusToRunStatus(stepStatus)
		}
	}
	queuedAt, err := asTime(col(row, idx, "queued_at"), "queued_at")
	if err != nil {
		return SessionRun{}, err
	}
	startedAt, err := asNullableTime(col(row, idx, "started_at"))
	if err != nil {
		return SessionRun{}, err
	}
	endedAt, err := asNullableTime(col(row, idx, "ended_at"))
	if err != nil {
		return SessionRun{}, err
	}
	eventName, err := asNullableString(col(row, idx, "event_name"))
	if err != nil {
		return SessionRun{}, err
	}

	cursor, err := encodeSessionCursor(runID, "queued_at", queuedAt)
	if err != nil {
		return SessionRun{}, fmt.Errorf("encoding session run cursor: %w", err)
	}

	return SessionRun{
		RunID:     runID,
		Function:  FunctionRef{Slug: functionSlug, AppID: appID, AppName: appName},
		EventName: eventName,
		Status:    runStatus,
		QueuedAt:  queuedAt,
		StartedAt: startedAt,
		EndedAt:   endedAt,
		Cursor:    cursor,
	}, nil
}
