package resolvers

import (
	"context"
	"fmt"
	"time"

	chdashboards "github.com/inngest/inngest/pkg/clickhouse/dashboards"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
	"github.com/inngest/inngest/pkg/duckdb/dashboards"
	"github.com/inngest/inngest/pkg/enums"
)

// Sessions backs Query.sessionKeys/sessions/sessionRuns -- the GQL
// counterpart of pkg/api/v2/endpoints_sessions.go, both calling directly
// into pkg/duckdb/dashboards' query-key registry against qr.DuckDB, the
// same dual-write connection Query.insights runs against
// (insights.go). Unlike Query.insights, there's no ad-hoc-SQL pipeline in
// between: these are backend-composed queries, not user-written SQL.
//
// Schema shape (SessionKey/SessionGroup/SessionRun/SessionFunction, plus
// field names/args) intentionally matches PR #4530 ("sessions oss",
// https://github.com/inngest/inngest/pull/4530) even though that PR's own
// resolvers read from the primary SQLite/Postgres store via
// pkg/cqrs/manager/sessions.go rather than DuckDB -- matching its schema
// means the already-shared dev-server-ui components (SessionKeys/
// SessionResults under ui/packages/components/src/Sessions) work against
// either backend unmodified.
//
// A nil qr.DuckDB means Sessions requires --duckdb dual-write to be
// enabled, the same "not wired up" contract Query.insights uses.

func (qr *queryResolver) SessionKeys(ctx context.Context, search *string, first int, after *string) (*models.SessionKeysConnection, error) {
	if qr.DuckDB == nil && qr.ClickHouse == nil {
		return nil, fmt.Errorf("sessions requires dual-write (--clickhouse or --duckdb) to be enabled")
	}
	if err := validateSessionsFirst(first); err != nil {
		return nil, err
	}

	var query string
	if search != nil {
		query = *search
	}

	if qr.ClickHouse != nil {
		result, err := chdashboards.ListSessionKeys(ctx, qr.ClickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, chdashboards.SessionKeysOpts{
			Search: query,
			Cursor: derefString(after),
			Limit:  first,
		})
		if err != nil {
			return nil, err
		}

		out := make([]*models.SessionKey, len(result.Keys))
		var endCursor string
		for i, key := range result.Keys {
			out[i] = &models.SessionKey{
				SessionKey: key.Key,
				CreatedAt:  key.CreatedAt,
			}
			endCursor = key.Cursor
		}
		return &models.SessionKeysConnection{Nodes: out, PageInfo: sessionsPageInfo(result.HasMore, endCursor)}, nil
	}

	result, err := dashboards.ListSessionKeys(ctx, qr.DuckDB, consts.DevServerAccountID, consts.DevServerEnvID, dashboards.SessionKeysOpts{
		Search: query,
		Cursor: derefString(after),
		Limit:  first,
	})
	if err != nil {
		return nil, err
	}

	out := make([]*models.SessionKey, len(result.Keys))
	var endCursor string
	for i, key := range result.Keys {
		out[i] = &models.SessionKey{
			SessionKey: key.Key,
			CreatedAt:  key.CreatedAt,
		}
		endCursor = key.Cursor
	}
	return &models.SessionKeysConnection{Nodes: out, PageInfo: sessionsPageInfo(result.HasMore, endCursor)}, nil
}

func (qr *queryResolver) Sessions(ctx context.Context, sessionKey string, sessionIDSearch *string, timeRange *models.TimeRangeInput, first int, after *string) (*models.SessionGroupsConnection, error) {
	if qr.DuckDB == nil && qr.ClickHouse == nil {
		return nil, fmt.Errorf("sessions requires dual-write (--clickhouse or --duckdb) to be enabled")
	}
	if err := validateSessionsFirst(first); err != nil {
		return nil, err
	}

	var idSearch string
	if sessionIDSearch != nil {
		idSearch = *sessionIDSearch
	}
	from, until := sessionTimeRange(timeRange)

	if qr.ClickHouse != nil {
		result, err := chdashboards.ListSessions(ctx, qr.ClickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, chdashboards.SessionsOpts{
			Key:      sessionKey,
			IDSearch: idSearch,
			From:     from,
			Until:    until,
			Cursor:   derefString(after),
			Limit:    first,
		})
		if err != nil {
			return nil, err
		}

		functionNames, err := qr.sessionFunctionNames(ctx)
		if err != nil {
			return nil, err
		}

		out := make([]*models.SessionGroup, len(result.Sessions))
		var endCursor string
		for i, group := range result.Sessions {
			endCursor = group.Cursor
			functions := make([]*models.SessionFunction, len(group.Functions))
			for j, fn := range group.Functions {
				functions[j] = &models.SessionFunction{Slug: fn.Slug, Name: functionNames(fn.Slug)}
			}

			out[i] = &models.SessionGroup{
				SessionKey:     sessionKey,
				SessionID:      group.ID,
				RunCount:       group.RunCount,
				FailedRunCount: group.FailedRunCount,
				FailureRate:    group.FailureRate(),
				LastActiveAt:   group.LastActiveAt,
				Functions:      functions,
			}
		}
		return &models.SessionGroupsConnection{Nodes: out, PageInfo: sessionsPageInfo(result.HasMore, endCursor)}, nil
	}

	result, err := dashboards.ListSessions(ctx, qr.DuckDB, consts.DevServerAccountID, consts.DevServerEnvID, dashboards.SessionsOpts{
		Key:      sessionKey,
		IDSearch: idSearch,
		From:     from,
		Until:    until,
		Cursor:   derefString(after),
		Limit:    first,
	})
	if err != nil {
		return nil, err
	}

	functionNames, err := qr.sessionFunctionNames(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]*models.SessionGroup, len(result.Sessions))
	var endCursor string
	for i, group := range result.Sessions {
		endCursor = group.Cursor
		functions := make([]*models.SessionFunction, len(group.Functions))
		for j, fn := range group.Functions {
			functions[j] = &models.SessionFunction{Slug: fn.Slug, Name: functionNames(fn.Slug)}
		}

		out[i] = &models.SessionGroup{
			SessionKey:     sessionKey,
			SessionID:      group.ID,
			RunCount:       group.RunCount,
			FailedRunCount: group.FailedRunCount,
			FailureRate:    group.FailureRate(),
			LastActiveAt:   group.LastActiveAt,
			Functions:      functions,
		}
	}
	return &models.SessionGroupsConnection{Nodes: out, PageInfo: sessionsPageInfo(result.HasMore, endCursor)}, nil
}

func (qr *queryResolver) SessionRuns(ctx context.Context, sessionKey string, sessionID string, timeRange *models.TimeRangeInput, first int, after *string) (*models.SessionRunsConnection, error) {
	if qr.DuckDB == nil && qr.ClickHouse == nil {
		return nil, fmt.Errorf("sessions requires dual-write (--clickhouse or --duckdb) to be enabled")
	}
	if err := validateSessionsFirst(first); err != nil {
		return nil, err
	}

	from, until := sessionTimeRange(timeRange)
	if qr.ClickHouse != nil {
		result, err := chdashboards.ListSessionRuns(ctx, qr.ClickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, chdashboards.SessionRunsOpts{
			Key:    sessionKey,
			ID:     sessionID,
			From:   from,
			Until:  until,
			Cursor: derefString(after),
			Limit:  first,
		})
		if err != nil {
			return nil, err
		}

		out := make([]*models.SessionRun, len(result.Runs))
		var endCursor string
		for i, run := range result.Runs {
			endCursor = run.Cursor
			sr := &models.SessionRun{
				ID:           run.RunID,
				FunctionSlug: run.Function.Slug,
				Status:       sessionRunStatusString(run.Status),
				QueuedAt:     run.QueuedAt,
			}
			if run.EventName != "" {
				eventName := run.EventName
				sr.EventName = &eventName
			}
			if !run.StartedAt.IsZero() {
				startedAt := run.StartedAt
				sr.StartedAt = &startedAt
			}
			if !run.EndedAt.IsZero() {
				endedAt := run.EndedAt
				sr.EndedAt = &endedAt
			}
			out[i] = sr
		}
		return &models.SessionRunsConnection{
			Nodes:      out,
			PageInfo:   sessionsPageInfo(result.HasMore, endCursor),
			SessionKey: sessionKey,
			SessionID:  sessionID,
			From:       from,
			Until:      until,
		}, nil
	}

	result, err := dashboards.ListSessionRuns(ctx, qr.DuckDB, consts.DevServerAccountID, consts.DevServerEnvID, dashboards.SessionRunsOpts{
		Key:    sessionKey,
		ID:     sessionID,
		From:   from,
		Until:  until,
		Cursor: derefString(after),
		Limit:  first,
	})
	if err != nil {
		return nil, err
	}

	out := make([]*models.SessionRun, len(result.Runs))
	var endCursor string
	for i, run := range result.Runs {
		endCursor = run.Cursor
		sr := &models.SessionRun{
			ID:           run.RunID,
			FunctionSlug: run.Function.Slug,
			Status:       sessionRunStatusString(run.Status),
			QueuedAt:     run.QueuedAt,
		}
		if run.EventName != "" {
			eventName := run.EventName
			sr.EventName = &eventName
		}
		if !run.StartedAt.IsZero() {
			startedAt := run.StartedAt
			sr.StartedAt = &startedAt
		}
		if !run.EndedAt.IsZero() {
			endedAt := run.EndedAt
			sr.EndedAt = &endedAt
		}
		out[i] = sr
	}
	return &models.SessionRunsConnection{
		Nodes:      out,
		PageInfo:   sessionsPageInfo(result.HasMore, endCursor),
		SessionKey: sessionKey,
		SessionID:  sessionID,
		From:       from,
		Until:      until,
	}, nil
}

// TotalCount counts the whole session (ignoring the page cursor), and
// only runs when the field is selected.
func (r *sessionRunsConnResolver) TotalCount(ctx context.Context, obj *models.SessionRunsConnection) (int, error) {
	if r.DuckDB == nil && r.ClickHouse == nil {
		return 0, fmt.Errorf("sessions requires dual-write (--clickhouse or --duckdb) to be enabled")
	}
	if r.ClickHouse != nil {
		return chdashboards.CountSessionRuns(ctx, r.ClickHouse.Read, consts.DevServerAccountID, consts.DevServerEnvID, chdashboards.SessionRunsOpts{
			Key:   obj.SessionKey,
			ID:    obj.SessionID,
			From:  obj.From,
			Until: obj.Until,
		})
	}
	return dashboards.CountSessionRuns(ctx, r.DuckDB, consts.DevServerAccountID, consts.DevServerEnvID, dashboards.SessionRunsOpts{
		Key:   obj.SessionKey,
		ID:    obj.SessionID,
		From:  obj.From,
		Until: obj.Until,
	})
}

// maxSessionsFirst matches /v2/sessions' max page size
// (pkg/api/v2/endpoints_sessions.go), which also errors rather than
// clamping an out-of-range limit.
const maxSessionsFirst = 100

func validateSessionsFirst(first int) error {
	if first < 1 {
		return fmt.Errorf("first must be at least 1")
	}
	if first > maxSessionsFirst {
		return fmt.Errorf("first cannot exceed %d", maxSessionsFirst)
	}
	return nil
}

// sessionsPageInfo builds a forward-only PageInfo, matching REST's
// sessionsPage: the cursor is only set when there's a next page.
func sessionsPageInfo(hasMore bool, endCursor string) *models.PageInfo {
	info := &models.PageInfo{HasNextPage: hasMore}
	if hasMore && endCursor != "" {
		info.EndCursor = &endCursor
	}
	return info
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// sessionFunctionNames returns a lookup from function slug to its
// registered display name, built once from qr.Data.GetFunctions --
// inngest.runs (pkg/duckdb/dashboards' data source) only carries a
// function's slug, not its human-facing Name, so this resolver-level
// join is what fills models.SessionFunction.Name. Falls back to the slug
// itself for an unknown slug (e.g. a function since removed).
func (qr *queryResolver) sessionFunctionNames(ctx context.Context) (func(slug string) string, error) {
	fns, err := qr.Data.GetFunctions(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolving function names: %w", err)
	}
	names := make(map[string]string, len(fns))
	for _, fn := range fns {
		names[fn.Slug] = fn.Name
	}
	return func(slug string) string {
		if name, ok := names[slug]; ok {
			return name
		}
		return slug
	}, nil
}

// sessionTimeRange unpacks input, leaving any unset bound zero for
// dashboards.ResolveSessionTimeRange to default (until=now, from=7 days
// before until) -- the same rule /v2/sessions uses.
func sessionTimeRange(input *models.TimeRangeInput) (from, until time.Time) {
	if input == nil {
		return time.Time{}, time.Time{}
	}
	if input.Until != nil {
		until = *input.Until
	}
	return input.From, until
}

// sessionRunStatusString renders run's status as one of the dev-server-ui
// shared FunctionRunStatus values (functionRun.ts's functionRunStatuses:
// FAILED/RUNNING/PAUSED/QUEUED/COMPLETED/CANCELLED/SKIPPED/WAITING/
// UNKNOWN) rather than enums.RunStatus's own String() -- that returns
// title-cased names straight off the enum ("Scheduled" for a queued run,
// not "Queued"), which would round-trip through the UI's
// isFunctionRunStatus type guard as an unrecognized value. Mirrors
// pkg/api/v2/endpoints_runs.go's toFunctionRunStatus mapping (same default
// on an unmapped/queued-shaped status).
func sessionRunStatusString(status enums.RunStatus) string {
	switch status {
	case enums.RunStatusCompleted:
		return "COMPLETED"
	case enums.RunStatusFailed:
		return "FAILED"
	case enums.RunStatusCancelled:
		return "CANCELLED"
	case enums.RunStatusRunning:
		return "RUNNING"
	case enums.RunStatusSkipped:
		return "SKIPPED"
	default:
		return "QUEUED"
	}
}
