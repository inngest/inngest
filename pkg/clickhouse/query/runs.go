package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	chinsights "github.com/inngest/inngest/pkg/clickhouse/insights"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/run"
	"github.com/oklog/ulid/v2"
)

const (
	closedRunSelectCols = `account_id, env_id, app_id, function_id, run_id,
	queued_at, started_at, ended_at, status,
	output,
	error,
	event_ids, is_deferred, defer_parent_fn_slug, trace_id, app_name, function_slug,
	attributes['_inngest.batch.id'] AS batch_id,
	attributes['_inngest.cron.schedule'] AS cron_schedule`

	openRunSelectCols = `account_id, env_id, app_id, function_id, run_id,
	queued_at, started_at, ended_at, status,
	CAST(NULL, 'Nullable(String)') AS output,
	CAST(NULL, 'Nullable(String)') AS error,
	event_ids, is_deferred, defer_parent_fn_slug, trace_id, app_name, function_slug,
	attributes['_inngest.batch.id'] AS batch_id,
	attributes['_inngest.cron.schedule'] AS cron_schedule`

	outerRunSelectCols = `account_id, env_id, app_id, function_id, run_id,
	queued_at, started_at, ended_at, status,
	output, error,
	event_ids, is_deferred, defer_parent_fn_slug, trace_id, app_name, function_slug,
	batch_id, cron_schedule`
)

// runStatusToStepStatusString maps a cqrs.TraceRun filter's RunStatus back
// to the StepStatus string runs.status / open_runs.status actually stores.
func runStatusToStepStatusString(s enums.RunStatus) (string, bool) {
	switch s {
	case enums.RunStatusScheduled:
		return enums.StepStatusQueued.String(), true
	case enums.RunStatusRunning:
		return enums.StepStatusRunning.String(), true
	case enums.RunStatusCompleted:
		return enums.StepStatusCompleted.String(), true
	case enums.RunStatusFailed:
		return enums.StepStatusFailed.String(), true
	case enums.RunStatusCancelled:
		return enums.StepStatusCancelled.String(), true
	case enums.RunStatusSkipped:
		return enums.StepStatusSkipped.String(), true
	default:
		return "", false
	}
}

func runTimeFieldColumn(f enums.TraceRunTime) string {
	switch f {
	case enums.TraceRunTimeStartedAt:
		return "started_at"
	case enums.TraceRunTimeEndedAt:
		return "ended_at"
	default:
		return "queued_at"
	}
}

// resolveAppAndFunctionFilters resolves filter.AppName / FunctionSlug into
// concrete AppID / FunctionID values via the embedded primary manager.
// Returns noMatch=true when a name/slug filter resolved to nothing.
func (m *Manager) resolveAppAndFunctionFilters(ctx context.Context, filter cqrs.GetTraceRunFilter) (resolved cqrs.GetTraceRunFilter, noMatch bool, err error) {
	resolved = filter

	if len(filter.AppName) > 0 {
		var ids []uuid.UUID
		for _, name := range filter.AppName {
			app, aerr := m.GetAppByName(ctx, filter.WorkspaceID, name)
			if aerr != nil {
				if errors.Is(aerr, sql.ErrNoRows) {
					continue
				}
				return cqrs.GetTraceRunFilter{}, false, fmt.Errorf("chquery: resolving app name %q: %w", name, aerr)
			}
			ids = append(ids, app.ID)
		}
		if len(ids) == 0 {
			return cqrs.GetTraceRunFilter{}, true, nil
		}
		resolved.AppID = append(append([]uuid.UUID{}, filter.AppID...), ids...)
	}

	if len(filter.FunctionSlug) > 0 {
		fns, ferr := m.GetFunctions(ctx)
		if ferr != nil {
			return cqrs.GetTraceRunFilter{}, false, fmt.Errorf("chquery: resolving function slugs: %w", ferr)
		}
		want := make(map[string]struct{}, len(filter.FunctionSlug))
		for _, slug := range filter.FunctionSlug {
			want[slug] = struct{}{}
		}
		var ids []uuid.UUID
		for _, fn := range fns {
			if _, ok := want[fn.Slug]; ok {
				ids = append(ids, fn.ID)
			}
		}
		if len(ids) == 0 {
			return cqrs.GetTraceRunFilter{}, true, nil
		}
		resolved.FunctionID = append(append([]uuid.UUID{}, resolved.FunctionID...), ids...)
	}

	return resolved, false, nil
}

// maxCELCountScan and maxCELRunsScan cap how many deduplicated candidate runs
// countTraceRunsInGo and GetTraceRuns scan when a CEL filter requires Go-side
// evaluation, preventing runaway full-table JSON scans on large tables.
// Overridable in tests.
var (
	maxCELCountScan = 50_000
	maxCELRunsScan  = 50_000
)

// buildRunsBaseWhere builds the WHERE predicates common to both `runs` and
// `open_runs FINAL`: tenant, app/function, event IDs, time range, and
// is_deferred. Status filtering is returned separately so callers apply it
// AFTER `LIMIT 1 BY run_id` deduplication (ensuring a closed row in `runs`
// always shadows a stale open row even when filtering for active statuses like
// `Running`). Timestamps are bound as millisecond Unix integers via
// fromUnixTimestamp64Milli(?) to avoid clickhouse-go/v2's positional time.Time
// second truncation.
func buildRunsBaseWhere(filter cqrs.GetTraceRunFilter, includeSkipped bool) (baseWhere string, baseArgs []any, statusWhere string, statusArgs []any, hasActiveStatus bool, tsField string, noMatch bool) {
	where := []string{"account_id = ?", "env_id = ?"}
	args := []any{filter.AccountID.String(), filter.WorkspaceID.String()}

	if len(filter.AppID) > 0 {
		for _, id := range filter.AppID {
			args = append(args, id.String())
		}
		where = append(where, fmt.Sprintf("app_id IN (%s)", makePlaceholders(len(filter.AppID))))
	}
	if len(filter.FunctionID) > 0 {
		for _, id := range filter.FunctionID {
			args = append(args, id.String())
		}
		where = append(where, fmt.Sprintf("function_id IN (%s)", makePlaceholders(len(filter.FunctionID))))
	}
	if len(filter.EventID) > 0 {
		for _, id := range filter.EventID {
			args = append(args, id.String())
		}
		where = append(where, fmt.Sprintf("hasAny(event_ids, [%s])", makePlaceholders(len(filter.EventID))))
	}

	hasActiveStatus = true
	if len(filter.Status) > 0 {
		hasActiveStatus = false
		var statusValues []string
		for _, s := range filter.Status {
			if v, ok := runStatusToStepStatusString(s); ok {
				statusValues = append(statusValues, v)
				if s == enums.RunStatusScheduled || s == enums.RunStatusRunning {
					hasActiveStatus = true
				}
			}
		}
		if len(statusValues) == 0 {
			return "", nil, "", nil, false, "", true
		}
		for _, v := range statusValues {
			statusArgs = append(statusArgs, v)
		}
		statusWhere = fmt.Sprintf("status IN (%s)", makePlaceholders(len(statusValues)))
	} else if !includeSkipped {
		// Mirror primary CQRS: ordinary unfiltered run lists omit skipped runs
		// unless IncludeSkipped is explicitly requested (or Status filters for
		// RunStatusSkipped above).
		statusWhere = "status != ?"
		statusArgs = []any{enums.StepStatusSkipped.String()}
	}

	tsField = runTimeFieldColumn(filter.TimeField)
	until := filter.Until
	if until.IsZero() {
		until = time.Now()
	}
	where = append(
		where,
		tsField+" >= fromUnixTimestamp64Milli(?)",
		tsField+" < fromUnixTimestamp64Milli(?)",
	)
	args = append(args, filter.From.UnixMilli(), until.UnixMilli())

	if filter.IsDeferred != nil {
		if *filter.IsDeferred {
			where = append(where, "is_deferred = true")
		} else {
			where = append(where, "is_deferred = false")
		}
	}

	return strings.Join(where, " AND "), args, statusWhere, statusArgs, hasActiveStatus, tsField, false
}

type runOrderSpec struct {
	col string
	dir string
}

func resolveRunOrderSpecs(order []cqrs.GetTraceRunOrder, fallbackTimeField enums.TraceRunTime) []runOrderSpec {
	if len(order) == 0 {
		return []runOrderSpec{{col: runTimeFieldColumn(fallbackTimeField), dir: "DESC"}}
	}
	seen := make(map[string]struct{}, len(order))
	specs := make([]runOrderSpec, 0, len(order))
	for _, o := range order {
		col := runTimeFieldColumn(o.Field)
		if _, dup := seen[col]; dup {
			continue
		}
		seen[col] = struct{}{}
		dir := "DESC"
		if o.Direction == enums.TraceRunOrderAsc {
			dir = "ASC"
		}
		specs = append(specs, runOrderSpec{col: col, dir: dir})
	}
	if len(specs) == 0 {
		return []runOrderSpec{{col: runTimeFieldColumn(fallbackTimeField), dir: "DESC"}}
	}
	return specs
}

// runOrderColExpr normalizes nullable run timestamp columns (started_at,
// ended_at) to Unix epoch 0 when NULL so ORDER BY and keyset seek predicates
// compare deterministically without SQL NULL absorption.
func runOrderColExpr(col string) string {
	if col == "queued_at" {
		return col
	}
	return fmt.Sprintf("coalesce(%s, fromUnixTimestamp64Milli(0))", col)
}

func formatRunOrderBy(specs []runOrderSpec) string {
	parts := make([]string, 0, len(specs)+1)
	for _, s := range specs {
		parts = append(parts, runOrderColExpr(s.col)+" "+s.dir)
	}
	parts = append(parts, "run_id ASC")
	return strings.Join(parts, ", ")
}

// buildRunsCursorSeek decodes a request cursor into a lexicographic keyset
// predicate matching (specs..., run_id ASC).
func buildRunsCursorSeek(cursorStr string, specs []runOrderSpec) (string, []any, error) {
	if cursorStr == "" {
		return "", nil, nil
	}
	cur := &cqrs.TracePageCursor{}
	if err := cur.Decode(cursorStr); err != nil {
		return "", nil, fmt.Errorf("chquery: decoding runs cursor: %w", err)
	}
	if cur.ID == "" {
		return "", nil, nil
	}
	vals := make([]int64, 0, len(specs))
	usedSpecs := make([]runOrderSpec, 0, len(specs))
	for _, s := range specs {
		tc := cur.Find(s.col)
		if tc == nil {
			break
		}
		usedSpecs = append(usedSpecs, s)
		vals = append(vals, tc.Value)
	}
	if len(usedSpecs) == 0 {
		return "", nil, nil
	}
	where, args := runsSeek(usedSpecs, vals, cur.ID)
	return where, args, nil
}

// runsSeek builds a lexicographic keyset-pagination predicate for rows after
// (vals..., runID) in (specs..., run_id ASC) order using millisecond precision.
func runsSeek(specs []runOrderSpec, vals []int64, runID string) (string, []any) {
	var (
		branches []string
		args     []any
	)
	for i := range specs {
		var parts []string
		for j := 0; j < i; j++ {
			parts = append(parts, fmt.Sprintf("%s = fromUnixTimestamp64Milli(?)", runOrderColExpr(specs[j].col)))
			args = append(args, vals[j])
		}
		cmp := ">"
		if specs[i].dir == "DESC" {
			cmp = "<"
		}
		parts = append(parts, fmt.Sprintf("%s %s fromUnixTimestamp64Milli(?)", runOrderColExpr(specs[i].col), cmp))
		args = append(args, vals[i])
		branches = append(branches, "("+strings.Join(parts, " AND ")+")")
	}

	// Tie-breaker branch: all sort columns equal AND run_id > ?
	var tieParts []string
	for j := range specs {
		tieParts = append(tieParts, fmt.Sprintf("%s = fromUnixTimestamp64Milli(?)", runOrderColExpr(specs[j].col)))
		args = append(args, vals[j])
	}
	tieParts = append(tieParts, "run_id > ?")
	args = append(args, runID)
	branches = append(branches, "("+strings.Join(tieParts, " AND ")+")")

	return "(" + strings.Join(branches, " OR ") + ")", args
}

func runOrderTimeMs(r *cqrs.TraceRun, orderCol string) int64 {
	var t time.Time
	switch orderCol {
	case "started_at":
		t = r.StartedAt
	case "ended_at":
		t = r.EndedAt
	default:
		t = r.QueuedAt
	}
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func runOrderValues(r *cqrs.TraceRun, specs []runOrderSpec) []int64 {
	vals := make([]int64, len(specs))
	for i, s := range specs {
		vals[i] = runOrderTimeMs(r, s.col)
	}
	return vals
}

func encodeRunsCursor(r *cqrs.TraceRun, specs []runOrderSpec) (string, error) {
	cursors := make(map[string]cqrs.TraceCursor, len(specs))
	for _, s := range specs {
		cursors[s.col] = cqrs.TraceCursor{
			Field: s.col,
			Value: runOrderTimeMs(r, s.col),
		}
	}
	c := cqrs.TracePageCursor{
		ID:      r.RunID,
		Cursors: cursors,
	}
	return c.Encode()
}

// GetTraceRun retrieves a single run by ID within the manager's bound tenant
// scope, checking closed `runs` and in-flight `open_runs FINAL WHERE ended_at
// IS NULL` with partition pruning derived from the run ULID's timestamp.
func (m *Manager) GetTraceRun(ctx context.Context, id cqrs.TraceRunIdentifier) (*cqrs.TraceRun, error) {
	accountID, envID, ok, err := m.resolveTenant(id.AccountID, id.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("run not found: %s", id.RunID)
	}

	closedWhere := []string{}
	openWhere := []string{}
	var closedArgs, openArgs []any

	if ts := id.RunID.Time(); ts > 0 {
		ms := int64(ts)
		closedWhere = append(closedWhere, "toYearWeek(queued_at) = toYearWeek(fromUnixTimestamp64Milli(?))")
		closedArgs = append(closedArgs, ms)
		openWhere = append(openWhere, "toYearWeek(queued_at) = toYearWeek(fromUnixTimestamp64Milli(?))")
		openArgs = append(openArgs, ms)
	}
	closedWhere = append(closedWhere, "account_id = ?", "env_id = ?", "run_id = ?")
	closedArgs = append(closedArgs, accountID.String(), envID.String(), id.RunID.String())
	openWhere = append(openWhere, "account_id = ?", "env_id = ?", "run_id = ?", "ended_at IS NULL")
	openArgs = append(openArgs, accountID.String(), envID.String(), id.RunID.String())

	query := fmt.Sprintf(`
SELECT %s
FROM (
  SELECT %s, toUInt8(0) AS _src, ingested_at AS _ingested_at
  FROM runs
  WHERE %s
  UNION ALL
  SELECT %s, toUInt8(1) AS _src, ingested_at AS _ingested_at
  FROM open_runs FINAL
  WHERE %s
)
ORDER BY _src ASC, isNull(ended_at) ASC, _ingested_at DESC
LIMIT 1`,
		outerRunSelectCols,
		closedRunSelectCols, strings.Join(closedWhere, " AND "),
		openRunSelectCols, strings.Join(openWhere, " AND "),
	)
	args := append(closedArgs, openArgs...)

	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying trace run: %w", err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("chquery: reading trace run row: %w", err)
		}
		return nil, fmt.Errorf("run not found: %s", id.RunID)
	}
	trun, err := scanTraceRun(rows)
	if err != nil {
		return nil, fmt.Errorf("chquery: scanning trace run row: %w", err)
	}
	return trun, nil
}

// GetTraceRunsByTriggerID returns every run triggered by the given event's
// internal ULID. It uses event_runs_lookup (plain MergeTree, partition-pruned
// by the trigger ULID's timestamp) to resolve run IDs, then loads those runs
// from runs UNION ALL open_runs FINAL in queued_at ASC order.
func (m *Manager) GetTraceRunsByTriggerID(ctx context.Context, triggerID ulid.ULID) ([]*cqrs.TraceRun, error) {
	accountID, envID, err := m.requireTenant()
	if err != nil {
		return nil, err
	}

	var lookupWhere []string
	var lookupArgs []any
	if ts := triggerID.Time(); ts > 0 {
		lookupWhere = append(lookupWhere, "toYearWeek(event_ts) = toYearWeek(fromUnixTimestamp64Milli(?))")
		lookupArgs = append(lookupArgs, int64(ts))
	}
	lookupWhere = append(lookupWhere, "account_id = ?", "env_id = ?", "internal_id = ?")
	lookupArgs = append(lookupArgs, accountID.String(), envID.String(), triggerID.String())

	lookupQuery := fmt.Sprintf(
		"SELECT DISTINCT run_id FROM event_runs_lookup WHERE %s",
		strings.Join(lookupWhere, " AND "),
	)
	lrows, err := m.conn.Query(ctx, lookupQuery, lookupArgs...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying event_runs_lookup: %w", err)
	}
	defer lrows.Close()

	var runIDStrings []string
	var parsedRunIDs []ulid.ULID
	allValidULIDs := true
	for lrows.Next() {
		var rid string
		if err := lrows.Scan(&rid); err != nil {
			return nil, fmt.Errorf("chquery: scanning event_runs_lookup row: %w", err)
		}
		runIDStrings = append(runIDStrings, rid)
		if parsed, err := ulid.Parse(rid); err == nil && parsed.Time() > 0 {
			parsedRunIDs = append(parsedRunIDs, parsed)
		} else {
			allValidULIDs = false
		}
	}
	if err := lrows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading event_runs_lookup rows: %w", err)
	}
	if len(runIDStrings) == 0 {
		return []*cqrs.TraceRun{}, nil
	}

	var closedWhere, openWhere []string
	var closedArgs, openArgs []any
	if allValidULIDs {
		if minMs, maxMs, ok := ulidTimeBounds(parsedRunIDs); ok {
			closedWhere = append(closedWhere, "toYearWeek(queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli(?)) AND toYearWeek(fromUnixTimestamp64Milli(?))")
			closedArgs = append(closedArgs, minMs, maxMs)
			openWhere = append(openWhere, "toYearWeek(queued_at) BETWEEN toYearWeek(fromUnixTimestamp64Milli(?)) AND toYearWeek(fromUnixTimestamp64Milli(?))")
			openArgs = append(openArgs, minMs, maxMs)
		}
	}
	inClause := fmt.Sprintf("run_id IN (%s)", makePlaceholders(len(runIDStrings)))
	closedWhere = append(closedWhere, "account_id = ?", "env_id = ?", inClause)
	closedArgs = append(closedArgs, accountID.String(), envID.String())
	openWhere = append(openWhere, "account_id = ?", "env_id = ?", inClause, "ended_at IS NULL")
	openArgs = append(openArgs, accountID.String(), envID.String())
	for _, rid := range runIDStrings {
		closedArgs = append(closedArgs, rid)
		openArgs = append(openArgs, rid)
	}

	query := fmt.Sprintf(`
SELECT %s
FROM (
  SELECT %s
  FROM (
    SELECT %s, toUInt8(0) AS _src, ingested_at AS _ingested_at
    FROM runs
    WHERE %s
    UNION ALL
    SELECT %s, toUInt8(1) AS _src, ingested_at AS _ingested_at
    FROM open_runs FINAL
    WHERE %s
  )
  ORDER BY _src ASC, isNull(ended_at) ASC, _ingested_at DESC
  LIMIT 1 BY run_id
)
ORDER BY queued_at ASC, run_id ASC`,
		outerRunSelectCols,
		outerRunSelectCols,
		closedRunSelectCols, strings.Join(closedWhere, " AND "),
		openRunSelectCols, strings.Join(openWhere, " AND "),
	)
	args := append(closedArgs, openArgs...)

	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying trace runs by trigger id: %w", err)
	}
	defer rows.Close()

	out := []*cqrs.TraceRun{}
	seen := make(map[string]struct{}, len(runIDStrings))
	for rows.Next() {
		trun, err := scanTraceRun(rows)
		if err != nil {
			return nil, fmt.Errorf("chquery: scanning trace run row: %w", err)
		}
		if _, dup := seen[trun.RunID]; dup {
			continue
		}
		seen[trun.RunID] = struct{}{}
		out = append(out, trun)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading trace run rows: %w", err)
	}
	return out, nil
}

// runsQuery holds the compiled immutable WHERE fragments for `runs` and
// `open_runs FINAL` plus the post-dedup mutable predicates (status, CEL event
// and output pushdowns) and optional Go CEL matcher.
type runsQuery struct {
	closedWhere     string
	closedArgs      []any
	openWhere       string
	openArgs        []any
	statusWhere     string
	statusArgs      []any
	eventFrag       string
	eventArgs       []any
	outputFrag      string
	outputArgs      []any
	includeOpenRuns bool
	matcher         *runCELMatcher
	noMatch         bool
}

// buildRunsQuery compiles filter + filter.CEL into ClickHouse SQL predicates
// for closed `runs` and (when applicable) `open_runs FINAL`, plus the exact Go
// CEL matcher.
//
// Mutable predicates (status, event inputs, output/error CEL pushdowns) are
// kept separate and applied AFTER `LIMIT 1 BY run_id` so a stale revision
// matching an older output or status can never be resurrected when a newer
// revision exists.
//
// Open runs never carry output/error (open_runs has no error column and
// open_runs_mv never populates output), and runCELMatcher rejects any run with
// no output/error whenever OutputExprList is non-empty. Similarly, filtering on
// ended_at or terminal-only statuses can never match open runs. In those cases
// includeOpenRuns is false so ClickHouse skips open_runs FINAL entirely.
func buildRunsQuery(ctx context.Context, filter cqrs.GetTraceRunFilter, includeSkipped bool) (runsQuery, error) {
	expHandler, err := run.NewExpressionHandler(ctx, run.WithExpressionHandlerBlob(filter.CEL, "\n"))
	if err != nil {
		return runsQuery{}, fmt.Errorf("%w: %v", cqrs.ErrInvalidRunExpression, err)
	}

	baseWhere, baseArgs, statusWhere, statusArgs, hasActiveStatus, tsField, noMatch := buildRunsBaseWhere(filter, includeSkipped)
	if noMatch {
		return runsQuery{noMatch: true}, nil
	}

	eventFilters, err := chinsights.CELEventFilters(ctx, expHandler.EventExprList)
	if err != nil {
		return runsQuery{}, fmt.Errorf("chquery: converting event CEL filter: %w", err)
	}
	eventFrag, eventArgs, err := chinsights.RenderWhereSQL(eventFilters)
	if err != nil {
		return runsQuery{}, fmt.Errorf("chquery: rendering event CEL filter: %w", err)
	}

	outputFilters, err := chinsights.CELOutputFilters(ctx, expHandler.OutputExprList)
	if err != nil {
		return runsQuery{}, fmt.Errorf("chquery: converting output CEL filter: %w", err)
	}
	outputFrag, outputArgs, err := chinsights.RenderWhereSQL(outputFilters)
	if err != nil {
		return runsQuery{}, fmt.Errorf("chquery: rendering output CEL filter: %w", err)
	}

	matcher, err := newRunCELMatcher(ctx, expHandler)
	if err != nil {
		return runsQuery{}, err
	}

	includeOpen := hasActiveStatus && len(expHandler.OutputExprList) == 0 && tsField != "ended_at"

	closedWhere := baseWhere
	closedArgs := append([]any{}, baseArgs...)

	var openWhere string
	var openArgs []any
	if includeOpen {
		openWhere = baseWhere + " AND ended_at IS NULL"
		openArgs = append([]any{}, baseArgs...)
	}

	return runsQuery{
		closedWhere:     closedWhere,
		closedArgs:      closedArgs,
		openWhere:       openWhere,
		openArgs:        openArgs,
		statusWhere:     statusWhere,
		statusArgs:      statusArgs,
		eventFrag:       eventFrag,
		eventArgs:       eventArgs,
		outputFrag:      outputFrag,
		outputArgs:      outputArgs,
		includeOpenRuns: includeOpen,
		matcher:         matcher,
	}, nil
}

// GetRuns delegates to GetTraceRuns so REST v2 run list callers read from
// ClickHouse instead of falling through to the embedded SQLite/Postgres manager.
func (m *Manager) GetRuns(ctx context.Context, opt cqrs.GetTraceRunOpt) ([]*cqrs.TraceRun, error) {
	return m.GetTraceRuns(ctx, opt)
}

// GetTraceRuns pages through runs in (TimeField, run_id) order. Without a
// CEL filter, LIMIT is pushed down directly. With one, the SQL is a superset
// prefilter, so candidates are fetched in keyset-paginated batches and
// re-checked in Go until opt.Items runs match or candidates run out.
func (m *Manager) GetTraceRuns(ctx context.Context, opt cqrs.GetTraceRunOpt) ([]*cqrs.TraceRun, error) {
	acct, env, ok, err := m.resolveTenant(opt.Filter.AccountID, opt.Filter.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []*cqrs.TraceRun{}, nil
	}
	opt.Filter.AccountID = acct
	opt.Filter.WorkspaceID = env

	resolvedFilter, noMatch, err := m.resolveAppAndFunctionFilters(ctx, opt.Filter)
	if err != nil {
		return nil, err
	}
	if noMatch {
		return []*cqrs.TraceRun{}, nil
	}
	opt.Filter = resolvedFilter

	rq, err := buildRunsQuery(ctx, opt.Filter, opt.IncludeSkipped)
	if err != nil {
		return nil, err
	}
	if rq.noMatch {
		return []*cqrs.TraceRun{}, nil
	}

	orderSpecs := resolveRunOrderSpecs(opt.Order, opt.Filter.TimeField)

	seekWhere, seekArgs, err := buildRunsCursorSeek(opt.Cursor, orderSpecs)
	if err != nil {
		return nil, err
	}

	var limit uint
	if opt.Items > 0 {
		limit = opt.Items
		if rq.matcher != nil {
			limit = celCandidateBatch(opt.Items)
		}
	}

	out := []*cqrs.TraceRun{}
	var totalScanned uint
	for {
		batchLimit := limit
		var (
			scanCap    uint
			hasScanCap bool
		)
		if rq.matcher != nil && maxCELRunsScan > 0 {
			if totalScanned > uint(maxCELRunsScan) {
				return nil, fmt.Errorf("%w: scanned more than %d candidate runs; narrow the time range or filter", ErrCELScanLimitExceeded, maxCELRunsScan)
			}
			remaining := uint(maxCELRunsScan) - totalScanned
			scanCap = remaining
			hasScanCap = true
			if batchLimit == 0 || batchLimit > remaining+1 {
				batchLimit = remaining + 1
			}
		}
		scanned, last, err := m.getTraceRunsBatch(ctx, opt, rq, orderSpecs, seekWhere, seekArgs, batchLimit, scanCap, hasScanCap, &out)
		if err != nil {
			return nil, err
		}
		totalScanned += scanned
		full := opt.Items > 0 && uint(len(out)) >= opt.Items
		if full || rq.matcher == nil || batchLimit == 0 || scanned < batchLimit {
			return out, nil
		}
		seekWhere, seekArgs = runsSeek(orderSpecs, runOrderValues(last, orderSpecs), last.RunID)
	}
}

func (m *Manager) getTraceRunsBatch(
	ctx context.Context,
	opt cqrs.GetTraceRunOpt,
	rq runsQuery,
	orderSpecs []runOrderSpec,
	seekWhere string,
	seekArgs []any,
	limit uint,
	scanCap uint,
	hasScanCap bool,
	out *[]*cqrs.TraceRun,
) (uint, *cqrs.TraceRun, error) {
	needInputs := rq.matcher != nil && len(rq.matcher.eventEvals) > 0
	needDedupInputs := needInputs || rq.eventFrag != "" || rq.outputFrag != ""

	closedCols := closedRunSelectCols
	openCols := openRunSelectCols
	dedupCols := outerRunSelectCols
	outerCols := outerRunSelectCols
	if needDedupInputs {
		closedCols += ", inputs"
		openCols += ", inputs"
		dedupCols += ", inputs"
	}
	if needInputs {
		outerCols += ", inputs"
	}

	// For a single queued_at sort, every span of a run shares the same
	// run_queued_at, so pushing keyset seek into each arm preserves
	// partition/minmax pruning. For started_at/ended_at or multi-column sorts,
	// apply seek after LIMIT 1 BY run_id so a stale duplicate row cannot leak
	// onto a later page.
	pushSeekInner := seekWhere != "" && len(orderSpecs) == 1 && orderSpecs[0].col == "queued_at"

	closedWhere := rq.closedWhere
	closedArgs := append([]any{}, rq.closedArgs...)
	if pushSeekInner {
		closedWhere += " AND " + seekWhere
		closedArgs = append(closedArgs, seekArgs...)
	}

	var (
		dedupSubquery string
		args          []any
	)
	if rq.includeOpenRuns {
		openWhere := rq.openWhere
		openArgs := append([]any{}, rq.openArgs...)
		if pushSeekInner {
			openWhere += " AND " + seekWhere
			openArgs = append(openArgs, seekArgs...)
		}
		dedupSubquery = fmt.Sprintf(`
  SELECT %s
  FROM (
    SELECT %s, toUInt8(0) AS _src, ingested_at AS _ingested_at FROM runs WHERE %s
    UNION ALL
    SELECT %s, toUInt8(1) AS _src, ingested_at AS _ingested_at FROM open_runs FINAL WHERE %s
  )
  ORDER BY _src ASC, isNull(ended_at) ASC, _ingested_at DESC
  LIMIT 1 BY run_id`,
			dedupCols,
			closedCols, closedWhere,
			openCols, openWhere,
		)
		args = append(closedArgs, openArgs...)
	} else {
		dedupSubquery = fmt.Sprintf(`
  SELECT %s
  FROM (
    SELECT %s, ingested_at AS _ingested_at FROM runs WHERE %s
  )
  ORDER BY isNull(ended_at) ASC, _ingested_at DESC
  LIMIT 1 BY run_id`,
			dedupCols,
			closedCols, closedWhere,
		)
		args = closedArgs
	}

	var outerPreds []string
	if rq.statusWhere != "" {
		outerPreds = append(outerPreds, rq.statusWhere)
		args = append(args, rq.statusArgs...)
	}
	if rq.eventFrag != "" {
		outerPreds = append(outerPreds, "("+rq.eventFrag+")")
		args = append(args, rq.eventArgs...)
	}
	if rq.outputFrag != "" {
		outerPreds = append(outerPreds, "("+rq.outputFrag+")")
		args = append(args, rq.outputArgs...)
	}
	if seekWhere != "" && !pushSeekInner {
		outerPreds = append(outerPreds, seekWhere)
		args = append(args, seekArgs...)
	}
	outerWhere := ""
	if len(outerPreds) > 0 {
		outerWhere = "\nWHERE " + strings.Join(outerPreds, " AND ")
	}

	query := fmt.Sprintf(`
SELECT %s
FROM (%s
)%s
ORDER BY %s`,
		outerCols, dedupSubquery, outerWhere, formatRunOrderBy(orderSpecs),
	)

	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, int64(limit))
	}

	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return 0, nil, fmt.Errorf("chquery: querying trace runs: %w", err)
	}
	defer rows.Close()

	var (
		scanned uint
		last    *cqrs.TraceRun
	)
	for rows.Next() {
		var (
			trun *cqrs.TraceRun
			err  error
		)
		if rq.matcher != nil {
			var (
				inputs []string
				runOut runOutput
			)
			if needInputs {
				trun, runOut, err = scanTraceRunOutput(rows, &inputs)
			} else {
				trun, runOut, err = scanTraceRunOutput(rows)
			}
			if err != nil {
				return 0, nil, fmt.Errorf("chquery: scanning trace run row: %w", err)
			}
			scanned++
			if hasScanCap && scanned > scanCap {
				return 0, nil, fmt.Errorf("%w: scanned more than %d candidate runs; narrow the time range or filter", ErrCELScanLimitExceeded, maxCELRunsScan)
			}
			last = trun
			ok, err := rq.matcher.match(ctx, inputs, runOut)
			if err != nil {
				return 0, nil, err
			}
			if !ok {
				continue
			}
		} else {
			trun, err = scanTraceRun(rows)
			if err != nil {
				return 0, nil, fmt.Errorf("chquery: scanning trace run row: %w", err)
			}
			scanned++
			last = trun
		}

		trun.Cursor, err = encodeRunsCursor(trun, orderSpecs)
		if err != nil {
			return 0, nil, fmt.Errorf("chquery: encoding run cursor: %w", err)
		}
		*out = append(*out, trun)
		if opt.Items > 0 && uint(len(*out)) >= opt.Items {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return 0, nil, fmt.Errorf("chquery: reading trace run rows: %w", err)
	}
	return scanned, last, nil
}

// runOutput holds a run's split output and error JSON bytes.
type runOutput struct {
	data, err []byte
}

func (m *Manager) GetTraceRunsCount(ctx context.Context, opt cqrs.GetTraceRunOpt) (int, error) {
	acct, env, ok, err := m.resolveTenant(opt.Filter.AccountID, opt.Filter.WorkspaceID)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}
	opt.Filter.AccountID = acct
	opt.Filter.WorkspaceID = env

	resolvedFilter, noMatch, err := m.resolveAppAndFunctionFilters(ctx, opt.Filter)
	if err != nil {
		return 0, err
	}
	if noMatch {
		return 0, nil
	}
	opt.Filter = resolvedFilter

	rq, err := buildRunsQuery(ctx, opt.Filter, opt.IncludeSkipped)
	if err != nil {
		return 0, err
	}
	if rq.noMatch {
		return 0, nil
	}

	if rq.matcher != nil {
		return m.countTraceRunsInGo(ctx, rq)
	}

	var query string
	var args []any
	outerWhere := ""
	if rq.statusWhere != "" {
		outerWhere = "\nWHERE " + rq.statusWhere
	}
	if rq.includeOpenRuns {
		query = fmt.Sprintf(`
SELECT count() AS c
FROM (
  SELECT run_id, status
  FROM (
    SELECT run_id, status, ended_at, toUInt8(0) AS _src, ingested_at AS _ingested_at FROM runs WHERE %s
    UNION ALL
    SELECT run_id, status, ended_at, toUInt8(1) AS _src, ingested_at AS _ingested_at FROM open_runs FINAL WHERE %s
  )
  ORDER BY _src ASC, isNull(ended_at) ASC, _ingested_at DESC
  LIMIT 1 BY run_id
)%s`,
			rq.closedWhere, rq.openWhere, outerWhere,
		)
		args = append(append([]any{}, rq.closedArgs...), rq.openArgs...)
	} else {
		query = fmt.Sprintf(`
SELECT count() AS c
FROM (
  SELECT run_id, status
  FROM runs
  WHERE %s
  ORDER BY isNull(ended_at) ASC, ingested_at DESC
  LIMIT 1 BY run_id
)%s`,
			rq.closedWhere, outerWhere,
		)
		args = append([]any{}, rq.closedArgs...)
	}
	if rq.statusWhere != "" {
		args = append(args, rq.statusArgs...)
	}

	n, err := scanCount(ctx, m.conn, query, args...)
	if err != nil {
		return 0, fmt.Errorf("chquery: querying trace run count: %w", err)
	}
	return int(n), nil
}

func (m *Manager) countTraceRunsInGo(ctx context.Context, rq runsQuery) (int, error) {
	needInputs := len(rq.matcher.eventEvals) > 0
	needOutput := len(rq.matcher.outputEvals) > 0
	needDedupInputs := needInputs || rq.eventFrag != "" || rq.outputFrag != ""
	needDedupOutput := needOutput || rq.outputFrag != ""

	var closedSelects, openSelects, dedupSelects, outerSelects []string
	if needDedupInputs {
		closedSelects = append(closedSelects, "inputs")
		openSelects = append(openSelects, "inputs")
		dedupSelects = append(dedupSelects, "inputs")
	}
	if needInputs {
		outerSelects = append(outerSelects, "inputs")
	}
	if needDedupOutput {
		closedSelects = append(closedSelects, "output", "error")
		openSelects = append(openSelects,
			"CAST(NULL, 'Nullable(String)') AS output",
			"CAST(NULL, 'Nullable(String)') AS error",
		)
		dedupSelects = append(dedupSelects, "output", "error")
	}
	if needOutput {
		outerSelects = append(outerSelects, "output", "error")
	}

	closedCols := strings.Join(closedSelects, ", ")
	openCols := strings.Join(openSelects, ", ")
	dedupCols := strings.Join(dedupSelects, ", ")
	outerCols := strings.Join(outerSelects, ", ")

	var outerPreds []string
	var outerArgs []any
	if rq.statusWhere != "" {
		outerPreds = append(outerPreds, rq.statusWhere)
		outerArgs = append(outerArgs, rq.statusArgs...)
	}
	if rq.eventFrag != "" {
		outerPreds = append(outerPreds, "("+rq.eventFrag+")")
		outerArgs = append(outerArgs, rq.eventArgs...)
	}
	if rq.outputFrag != "" {
		outerPreds = append(outerPreds, "("+rq.outputFrag+")")
		outerArgs = append(outerArgs, rq.outputArgs...)
	}
	outerWhere := ""
	if len(outerPreds) > 0 {
		outerWhere = "\nWHERE " + strings.Join(outerPreds, " AND ")
	}

	var query string
	var args []any
	if rq.includeOpenRuns {
		query = fmt.Sprintf(`
SELECT %s
FROM (
  SELECT run_id, queued_at, status, %s
  FROM (
    SELECT run_id, queued_at, status, ended_at, toUInt8(0) AS _src, ingested_at AS _ingested_at, %s FROM runs WHERE %s
    UNION ALL
    SELECT run_id, queued_at, status, ended_at, toUInt8(1) AS _src, ingested_at AS _ingested_at, %s FROM open_runs FINAL WHERE %s
  )
  ORDER BY _src ASC, isNull(ended_at) ASC, _ingested_at DESC
  LIMIT 1 BY run_id
)%s
ORDER BY queued_at DESC, run_id ASC`,
			outerCols, dedupCols,
			closedCols, rq.closedWhere,
			openCols, rq.openWhere,
			outerWhere,
		)
		args = append(append([]any{}, rq.closedArgs...), rq.openArgs...)
	} else {
		query = fmt.Sprintf(`
SELECT %s
FROM (
  SELECT run_id, queued_at, status, %s
  FROM (
    SELECT run_id, queued_at, status, ended_at, ingested_at AS _ingested_at, %s FROM runs WHERE %s
  )
  ORDER BY isNull(ended_at) ASC, _ingested_at DESC
  LIMIT 1 BY run_id
)%s
ORDER BY queued_at DESC, run_id ASC`,
			outerCols, dedupCols,
			closedCols, rq.closedWhere,
			outerWhere,
		)
		args = append([]any{}, rq.closedArgs...)
	}
	args = append(args, outerArgs...)
	if maxCELCountScan > 0 {
		query += "\nLIMIT ?"
		args = append(args, int64(maxCELCountScan+1))
	}

	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("chquery: querying trace run count: %w", err)
	}
	defer rows.Close()

	n := 0
	scanned := 0
	for rows.Next() {
		scanned++
		if maxCELCountScan > 0 && scanned > maxCELCountScan {
			return 0, fmt.Errorf("%w: scanned more than %d candidate runs; narrow the time range or filter", ErrCELScanLimitExceeded, maxCELCountScan)
		}
		var (
			inputs     []string
			outputJSON *string
			errorJSON  *string
		)
		dest := make([]any, 0, 3)
		if needInputs {
			dest = append(dest, &inputs)
		}
		if needOutput {
			dest = append(dest, &outputJSON, &errorJSON)
		}
		if err := rows.Scan(dest...); err != nil {
			return 0, fmt.Errorf("chquery: scanning trace run count row: %w", err)
		}
		ok, err := rq.matcher.match(ctx, inputs, runOutput{
			data: nullableJSONBytes(outputJSON),
			err:  nullableJSONBytes(errorJSON),
		})
		if err != nil {
			return 0, err
		}
		if ok {
			n++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("chquery: reading trace run count rows: %w", err)
	}
	return n, nil
}

func scanTraceRun(rows chdriver.Rows, extra ...any) (*cqrs.TraceRun, error) {
	trun, _, err := scanTraceRunOutput(rows, extra...)
	return trun, err
}

// scanTraceRunOutput scans one row matching outerRunSelectCols (plus optional
// trailing extra columns) into *cqrs.TraceRun and its split runOutput.
func scanTraceRunOutput(rows chdriver.Rows, extra ...any) (*cqrs.TraceRun, runOutput, error) {
	var (
		accountID         uuid.UUID
		envID             uuid.UUID
		appID             uuid.UUID
		functionID        uuid.UUID
		runID             string
		queuedAt          time.Time
		startedAt         *time.Time
		endedAt           *time.Time
		status            string
		outputJSON        *string
		errorJSON         *string
		eventIDs          []string
		isDeferred        bool
		deferParentFnSlug *string
		traceID           *string
		appName           string
		functionSlug      string
		batchIDStr        string
		cronScheduleStr   string
	)
	dest := append([]any{
		&accountID, &envID, &appID, &functionID, &runID,
		&queuedAt, &startedAt, &endedAt, &status,
		&outputJSON, &errorJSON,
		&eventIDs, &isDeferred, &deferParentFnSlug, &traceID,
		&appName, &functionSlug,
		&batchIDStr, &cronScheduleStr,
	}, extra...)
	if err := rows.Scan(dest...); err != nil {
		return nil, runOutput{}, err
	}

	runStatus := enums.RunStatusUnknown
	if status != "" {
		if stepStatus, err := enums.StepStatusString(status); err == nil {
			runStatus = enums.StepStatusToRunStatus(stepStatus)
		}
	}

	out := runOutput{
		data: nullableJSONBytes(outputJSON),
		err:  nullableJSONBytes(errorJSON),
	}

	var triggerIDs []string
	if len(eventIDs) > 0 {
		triggerIDs = eventIDs
	}

	var (
		batchID      *ulid.ULID
		isBatch      bool
		cronSchedule *string
	)
	if batchIDStr != "" {
		if parsed, err := ulid.Parse(batchIDStr); err == nil {
			batchID = &parsed
			isBatch = true
		}
	}
	if cronScheduleStr != "" {
		cron := cronScheduleStr
		cronSchedule = &cron
	}

	return &cqrs.TraceRun{
		AccountID:               accountID,
		WorkspaceID:             envID,
		AppID:                   appID,
		FunctionID:              functionID,
		RunID:                   runID,
		TraceID:                 nullableString(traceID),
		QueuedAt:                queuedAt,
		StartedAt:               nullableTime(startedAt),
		EndedAt:                 nullableTime(endedAt),
		Output:                  cqrs.SpanOutputEnvelope(out.data, out.err),
		Status:                  runStatus,
		TriggerIDs:              triggerIDs,
		IsBatch:                 isBatch,
		BatchID:                 batchID,
		CronSchedule:            cronSchedule,
		IsDeferred:              isDeferred,
		DeferParentFunctionSlug: nullableString(deferParentFnSlug),
		AppName:                 appName,
		FunctionSlug:            functionSlug,
	}, out, nil
}
