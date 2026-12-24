package resolvers

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	chinsights "github.com/inngest/inngest/pkg/clickhouse/insights"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/coreapi/graph/models"
	"github.com/inngest/inngest/pkg/duckdb/insights"
	"github.com/inngest/inngest/pkg/duckdb/parser"
	"github.com/inngest/inngest/pkg/logger"
)

// errInsightsInternal is what Insights returns in place of a recovered panic.
var errInsightsInternal = errors.New("insights: internal error running query")

// transpileInsights and executeInsights are seams for tests to inject a
// panic; production always uses the insights package's own functions.
var (
	transpileInsights = insights.Transpile
	executeInsights   = insights.Execute
)

// Insights backs Query.insights — see
// docs/plans/010-duckdb-insights-query-layer.md. Requires --duckdb dual-
// write to have started successfully (qr.DuckDB non-nil); unlike Data
// (Runs/RunTrace/etc.), there's no non-DuckDB fallback to fall through to,
// so a nil DuckDB errors clearly rather than resolving empty — matching
// 007/008's precedent of a clear GQL error over a silent empty result.
func (qr *queryResolver) Insights(ctx context.Context, sql string) (res *models.InsightsQueryResult, err error) {
	if qr.ClickHouse != nil {
		return qr.insightsClickHouse(ctx, sql)
	}
	if qr.DuckDB == nil {
		return nil, fmt.Errorf("insights requires dual-write (--clickhouse or --duckdb) to be enabled")
	}

	start := time.Now()

	// The insights pipeline walks arbitrary user-shaped ASTs; a bug there
	// must fail this one query, not the request (or, off the GQL path, the
	// process). The query text isn't logged: it's user data.
	defer func() {
		if r := recover(); r != nil {
			logger.StdlibLogger(ctx).Error("insights: recovered panic running query",
				"panic", r, "stack", string(debug.Stack()))
			recordInsightsQueryMetrics(ctx, start, insights.QueryStatusInternalError, "", 0)
			res, err = nil, errInsightsInternal
		}
	}()

	// SHOW TABLES / DESCRIBE <table> answer entirely from this package's
	// own static schema registry (tables.go) -- no SQL parsing, no
	// rewrite, no database round trip. Checked before Transpile since
	// neither form is valid SELECT syntax the parser understands at all.
	if sc, ok, err := insights.TryShortCircuit(sql); ok {
		if err != nil {
			if verr, ok := errors.AsType[*insights.ValidationError](err); ok {
				recordInsightsQueryMetrics(ctx, start, insights.QueryStatusMetaError, "", 0)
				return emptyInsightsResultWithDiagnostic(verr.Diagnostic()), nil
			}
			recordInsightsQueryMetrics(ctx, start, insights.QueryStatusMetaError, "", 0)
			return nil, err
		}
		recordInsightsQueryMetrics(ctx, start, insights.QueryStatusMeta, "", len(sc.Result.Rows))
		return toShortCircuitResult(sc), nil
	}

	// consts.DevServerAccountID/EnvID, matching every other resolver in
	// this package (app.go, events.go, runs_v2.go, ...) — this GQL layer
	// has no per-request, auth-derived account/env ID to draw from today.
	// See docs/plans/012-duckdb-insights-query-layer-plan.md's Global
	// Constraints on env scoping.
	tr, err := transpileInsights(sql, consts.DevServerAccountID, consts.DevServerEnvID)
	if err != nil {
		// A rejected query (bad SQL, unknown table/column, disallowed
		// function, ...) still resolves as a normal (empty) result with a
		// fatal diagnostic attached, rather than a bare top-level GQL
		// error -- this is what lets the UI point at exactly where the
		// query is wrong (a Monaco marker) instead of just showing a
		// generic error banner. Transpile's own contract is unchanged: it
		// still rejects the query outright, same as ever.
		if verr, ok := errors.AsType[*insights.ValidationError](err); ok {
			recordInsightsQueryMetrics(ctx, start, insights.QueryStatusValidationError, "", 0)
			return emptyInsightsResultWithDiagnostic(verr.Diagnostic()), nil
		}
		recordInsightsQueryMetrics(ctx, start, insights.QueryStatusParseError, "", 0)
		return nil, err
	}

	result, err := executeInsights(ctx, qr.DuckDB, tr)
	if err != nil {
		// A query that parsed and validated can still fail once it
		// actually runs (a stale allowlist entry a macro doesn't project,
		// a runtime type conversion this package's static checks can't
		// see coming, ...). Route it through the same diagnostic-result
		// path as a *ValidationError rather than a bare top-level GQL
		// error, for the same reason: the UI can render it as a query
		// problem instead of a generic error banner.
		if eerr, ok := errors.AsType[*insights.ExecutionError](err); ok {
			recordInsightsQueryMetrics(ctx, start, insights.QueryStatusExecutionError, tr.PrimaryTable, 0)
			return emptyInsightsResultWithDiagnostic(insights.ExecutionDiagnostic(eerr)), nil
		}
		recordInsightsQueryMetrics(ctx, start, insights.QueryStatusExecutionError, tr.PrimaryTable, 0)
		return nil, err
	}

	recordInsightsQueryMetrics(ctx, start, insights.QueryStatusOK, tr.PrimaryTable, len(result.Rows))
	return toInsightsQueryResult(tr, result), nil
}

// recordInsightsQueryMetrics records this resolver's per-query metrics
// via insights.RecordQueryMetrics, shared w/ the REST endpoint.
func recordInsightsQueryMetrics(ctx context.Context, start time.Time, status, primaryTable string, rowCount int) {
	insights.RecordQueryMetrics(ctx, pkgName, start, status, primaryTable, rowCount)
}

func emptyInsightsResultWithDiagnostic(d insights.Diagnostic) *models.InsightsQueryResult {
	return &models.InsightsQueryResult{
		Columns:     []*models.InsightsQueryColumn{},
		Rows:        [][]any{},
		Info:        &models.InsightsQueryInfo{Tables: []string{}},
		Diagnostics: []*models.InsightsDiagnostic{toGQLDiagnostic(d)},
	}
}

func toInsightsQueryResult(tr *insights.TranspileResult, result *insights.Result) *models.InsightsQueryResult {
	columns := make([]*models.InsightsQueryColumn, len(result.Columns))
	for i, c := range result.Columns {
		columns[i] = &models.InsightsQueryColumn{
			Name:      c.Name,
			Type:      toGQLColumnType(c.Type),
			PathHints: toGQLPathHints(c.PathHints),
		}
	}

	var primaryTable *string
	if tr.PrimaryTable != "" {
		primaryTable = &tr.PrimaryTable
	}

	diagnostics := make([]*models.InsightsDiagnostic, len(tr.Diagnostics))
	for i, d := range tr.Diagnostics {
		diagnostics[i] = toGQLDiagnostic(d)
	}

	return &models.InsightsQueryResult{
		Columns: columns,
		// JSONSafeValue's encoding, shared w/ the REST endpoint: Unknown's
		// json.Marshal rejects NaN/Inf outright, and a JS client can't read
		// an integer past 2^53 exactly.
		Rows: insights.JSONSafeRows(result.Rows),
		Info: &models.InsightsQueryInfo{
			PrimaryTable: primaryTable,
			Tables:       tr.Tables,
			Limited:      tr.Limited,
		},
		Diagnostics: diagnostics,
	}
}

// toShortCircuitResult mirrors toInsightsQueryResult's shape for a
// TryShortCircuit result -- no PrimaryTable/ColumnHints/Diagnostics/Limited,
// since none of those pipeline concepts apply to a query that never went
// through Transpile.
func toShortCircuitResult(sc *insights.ShortCircuitResult) *models.InsightsQueryResult {
	columns := make([]*models.InsightsQueryColumn, len(sc.Result.Columns))
	for i, c := range sc.Result.Columns {
		columns[i] = &models.InsightsQueryColumn{Name: c.Name, Type: toGQLColumnType(c.Type)}
	}
	return &models.InsightsQueryResult{
		Columns: columns,
		Rows:    insights.JSONSafeRows(sc.Result.Rows),
		Info:    &models.InsightsQueryInfo{Tables: sc.Tables},
	}
}

func toGQLDiagnostic(d insights.Diagnostic) *models.InsightsDiagnostic {
	return &models.InsightsDiagnostic{
		Start:    toGQLPosition(d.Start),
		End:      toGQLPosition(d.End),
		Severity: toGQLDiagnosticSeverity(d.Severity),
		Code:     d.Code,
		Message:  d.Message,
	}
}

func toGQLPosition(p parser.Position) *models.InsightsDiagnosticPosition {
	return &models.InsightsDiagnosticPosition{Line: p.Line, Column: p.Column}
}

func toGQLDiagnosticSeverity(s insights.DiagnosticSeverity) models.InsightsDiagnosticSeverity {
	switch s {
	case insights.DiagnosticWarning:
		return models.InsightsDiagnosticSeverityWarning
	case insights.DiagnosticError:
		return models.InsightsDiagnosticSeverityError
	default:
		return models.InsightsDiagnosticSeverityInfo
	}
}

func toGQLColumnType(t insights.ColumnType) models.InsightsColumnType {
	switch t {
	case insights.ColumnTypeString:
		return models.InsightsColumnTypeString
	case insights.ColumnTypeNumber:
		return models.InsightsColumnTypeNumber
	case insights.ColumnTypeBoolean:
		return models.InsightsColumnTypeBoolean
	case insights.ColumnTypeDatetime:
		return models.InsightsColumnTypeDatetime
	case insights.ColumnTypeJSON:
		return models.InsightsColumnTypeJSON
	default:
		return models.InsightsColumnTypeUnknown
	}
}

// toGQLPathHints converts a column's whole []insights.PathHint verbatim --
// see gql.schema.graphql's InsightsPathHint/InsightsPathSegment doc
// comments for how a consumer (a UI cell-detail renderer, ultimately)
// reads path/wildcard entries the same way pkg/duckdb/insights' own
// resolveSubPathHint/resolveArrayElementHint do. A HintNone entry (never
// actually produced by pkg/duckdb/insights, whose own hint() lookups
// treat "not found" as HintNone without materializing an entry for it)
// is skipped defensively rather than surfaced as a meaningless hint.
func toGQLPathHints(hints []insights.PathHint) []*models.InsightsPathHint {
	out := make([]*models.InsightsPathHint, 0, len(hints))
	for _, ph := range hints {
		hint := toGQLColumnHint(ph.Hint)
		if hint == nil {
			continue
		}
		out = append(out, &models.InsightsPathHint{
			Path: toGQLPathSegments(ph.Path),
			Hint: *hint,
		})
	}
	return out
}

func toGQLPathSegments(path []insights.PathSegment) []*models.InsightsPathSegment {
	segs := make([]*models.InsightsPathSegment, len(path))
	for i, s := range path {
		seg := &models.InsightsPathSegment{Wildcard: s.Wildcard}
		if !s.Wildcard {
			key := s.Key
			seg.Key = &key
		}
		segs[i] = seg
	}
	return segs
}

func toGQLColumnHint(h insights.ColumnHint) *models.InsightsColumnHint {
	var hint models.InsightsColumnHint
	switch h {
	case insights.HintAppID:
		hint = models.InsightsColumnHintAppID
	case insights.HintFunctionID:
		hint = models.InsightsColumnHintFunctionID
	case insights.HintRunID:
		hint = models.InsightsColumnHintRunID
	case insights.HintEventID:
		hint = models.InsightsColumnHintEventID
	case insights.HintSession:
		hint = models.InsightsColumnHintSession
	default:
		return nil
	}
	return &hint
}

func (qr *queryResolver) insightsClickHouse(ctx context.Context, sql string) (res *models.InsightsQueryResult, err error) {
	if qr.ClickHouse.ReadOnly == nil {
		return nil, fmt.Errorf("insights in remote/cloud ClickHouse mode requires --clickhouse-readonly-dsn pointing to a dedicated read-only user (e.g. inngest_insights)")
	}
	start := time.Now()

	defer func() {
		if r := recover(); r != nil {
			logger.StdlibLogger(ctx).Error("insights: recovered panic running clickhouse query",
				"panic", r, "stack", string(debug.Stack()))
			chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusInternalError, "", 0)
			res, err = nil, errInsightsInternal
		}
	}()

	if sc, ok, err := chinsights.TryShortCircuit(sql); ok {
		if err != nil {
			if verr, ok := errors.AsType[*chinsights.ValidationError](err); ok {
				chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusMetaError, "", 0)
				return emptyCHInsightsResultWithDiagnostic(verr.Diagnostic()), nil
			}
			chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusMetaError, "", 0)
			return nil, err
		}
		chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusMeta, "", len(sc.Result.Rows))
		return toCHShortCircuitResult(sc), nil
	}

	tr, err := chinsights.Transpile(sql, consts.DevServerAccountID, consts.DevServerEnvID)
	if err != nil {
		if verr, ok := errors.AsType[*chinsights.ValidationError](err); ok {
			chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusValidationError, "", 0)
			return emptyCHInsightsResultWithDiagnostic(verr.Diagnostic()), nil
		}
		chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusParseError, "", 0)
		return nil, err
	}

	result, err := chinsights.Execute(ctx, qr.ClickHouse.ReadOnly, qr.ClickHouse.CancelQuery, tr)
	if err != nil {
		if eerr, ok := errors.AsType[*chinsights.ExecutionError](err); ok {
			chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusExecutionError, tr.PrimaryTable, 0)
			return emptyCHInsightsResultWithDiagnostic(chinsights.ExecutionDiagnostic(eerr)), nil
		}
		chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusExecutionError, tr.PrimaryTable, 0)
		return nil, err
	}

	chinsights.RecordQueryMetrics(ctx, pkgName, start, chinsights.QueryStatusOK, tr.PrimaryTable, len(result.Rows))
	return toCHInsightsQueryResult(tr, result), nil
}

func emptyCHInsightsResultWithDiagnostic(d chinsights.Diagnostic) *models.InsightsQueryResult {
	return &models.InsightsQueryResult{
		Columns:     []*models.InsightsQueryColumn{},
		Rows:        [][]any{},
		Info:        &models.InsightsQueryInfo{Tables: []string{}},
		Diagnostics: []*models.InsightsDiagnostic{toCHGQLDiagnostic(d)},
	}
}

func toCHInsightsQueryResult(tr *chinsights.TranspileResult, result *chinsights.Result) *models.InsightsQueryResult {
	columns := make([]*models.InsightsQueryColumn, len(result.Columns))
	for i, c := range result.Columns {
		columns[i] = &models.InsightsQueryColumn{
			Name:      c.Name,
			Type:      toCHGQLColumnType(c.Type),
			PathHints: toCHGQLPathHints(c.PathHints),
		}
	}

	var primaryTable *string
	if tr.PrimaryTable != "" {
		primaryTable = &tr.PrimaryTable
	}

	diagnostics := make([]*models.InsightsDiagnostic, len(tr.Diagnostics))
	for i, d := range tr.Diagnostics {
		diagnostics[i] = toCHGQLDiagnostic(d)
	}

	return &models.InsightsQueryResult{
		Columns: columns,
		Rows:    chinsights.JSONSafeRows(result.Rows),
		Info: &models.InsightsQueryInfo{
			PrimaryTable: primaryTable,
			Tables:       tr.Tables,
			Limited:      tr.Limited,
		},
		Diagnostics: diagnostics,
	}
}

func toCHShortCircuitResult(sc *chinsights.ShortCircuitResult) *models.InsightsQueryResult {
	columns := make([]*models.InsightsQueryColumn, len(sc.Result.Columns))
	for i, c := range sc.Result.Columns {
		columns[i] = &models.InsightsQueryColumn{Name: c.Name, Type: toCHGQLColumnType(c.Type)}
	}
	return &models.InsightsQueryResult{
		Columns: columns,
		Rows:    chinsights.JSONSafeRows(sc.Result.Rows),
		Info:    &models.InsightsQueryInfo{Tables: sc.Tables},
	}
}

func toCHGQLDiagnostic(d chinsights.Diagnostic) *models.InsightsDiagnostic {
	return &models.InsightsDiagnostic{
		Start:    &models.InsightsDiagnosticPosition{Line: d.Start.Line, Column: d.Start.Column},
		End:      &models.InsightsDiagnosticPosition{Line: d.End.Line, Column: d.End.Column},
		Severity: toCHGQLDiagnosticSeverity(d.Severity),
		Code:     d.Code,
		Message:  d.Message,
	}
}

func toCHGQLDiagnosticSeverity(s chinsights.DiagnosticSeverity) models.InsightsDiagnosticSeverity {
	switch s {
	case chinsights.DiagnosticWarning:
		return models.InsightsDiagnosticSeverityWarning
	case chinsights.DiagnosticError:
		return models.InsightsDiagnosticSeverityError
	default:
		return models.InsightsDiagnosticSeverityInfo
	}
}

func toCHGQLColumnType(t chinsights.ColumnType) models.InsightsColumnType {
	switch t {
	case chinsights.ColumnTypeString:
		return models.InsightsColumnTypeString
	case chinsights.ColumnTypeNumber:
		return models.InsightsColumnTypeNumber
	case chinsights.ColumnTypeBoolean:
		return models.InsightsColumnTypeBoolean
	case chinsights.ColumnTypeDatetime:
		return models.InsightsColumnTypeDatetime
	case chinsights.ColumnTypeJSON:
		return models.InsightsColumnTypeJSON
	default:
		return models.InsightsColumnTypeUnknown
	}
}

func toCHGQLPathHints(hints []chinsights.PathHint) []*models.InsightsPathHint {
	out := make([]*models.InsightsPathHint, 0, len(hints))
	for _, ph := range hints {
		hint := toCHGQLColumnHint(ph.Hint)
		if hint == nil {
			continue
		}
		segs := make([]*models.InsightsPathSegment, len(ph.Path))
		for i, s := range ph.Path {
			seg := &models.InsightsPathSegment{Wildcard: s.Wildcard}
			if !s.Wildcard {
				key := s.Key
				seg.Key = &key
			}
			segs[i] = seg
		}
		out = append(out, &models.InsightsPathHint{
			Path: segs,
			Hint: *hint,
		})
	}
	return out
}

func toCHGQLColumnHint(h chinsights.ColumnHint) *models.InsightsColumnHint {
	var hint models.InsightsColumnHint
	switch h {
	case chinsights.HintAppID:
		hint = models.InsightsColumnHintAppID
	case chinsights.HintFunctionID:
		hint = models.InsightsColumnHintFunctionID
	case chinsights.HintRunID:
		hint = models.InsightsColumnHintRunID
	case chinsights.HintEventID:
		hint = models.InsightsColumnHintEventID
	case chinsights.HintSession:
		hint = models.InsightsColumnHintSession
	default:
		return nil
	}
	return &hint
}
