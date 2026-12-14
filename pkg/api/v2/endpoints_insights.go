package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	chinsights "github.com/inngest/inngest/pkg/clickhouse/insights"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/duckdb/insights"
	"github.com/inngest/inngest/pkg/logger"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// insightsMetricsPkgName tags QueryInsights' metrics (the GQL resolver's
// are tagged "coreapi.graph.resolvers").
const insightsMetricsPkgName = "api.v2"

// transpileInsights and executeInsights are seams for tests to inject a
// panic; production always uses the insights package's own functions.
var (
	transpileInsights = insights.Transpile
	executeInsights   = insights.Execute
)

// QueryInsights backs POST /v2/insights/query -- the REST counterpart of
// GQL's Query.insights (pkg/coreapi/graph/resolvers/insights.go), running
// the same pkg/duckdb/insights pipeline: TryShortCircuit (SHOW TABLES/
// DESCRIBE) short-circuits entirely, otherwise Transpile then Execute
// against s.duckDB. Like that resolver, a query that fails to validate or
// execute still resolves as a normal (200) response with a fatal
// diagnostic attached rather than a top-level error -- QueryInsightsData's
// own diagnostics field exists for exactly this, matching the resolver's
// precedent that this is a query problem a client can point back at, not
// an API failure.
func (s *Service) QueryInsights(ctx context.Context, req *apiv2.QueryInsightsRequest) (resp *apiv2.QueryInsightsResponse, err error) {
	// Zero until the query actually starts running, so a rate limited or
	// dual-write-off request records no query metrics (same as GQL).
	var start time.Time

	// The insights pipeline walks arbitrary user-shaped ASTs; a bug there
	// must fail this one request with a 500, not crash the gRPC server. The
	// query text isn't logged: it's user data.
	defer func() {
		if r := recover(); r != nil {
			logger.StdlibLogger(ctx).Error("insights: recovered panic running query",
				"panic", r, "stack", string(debug.Stack()))
			if !start.IsZero() {
				insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusInternalError, "", 0)
			}
			resp, err = nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError,
				"Internal error running the Insights query.")
		}
	}()

	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_QueryInsights_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no query was executed.")
	}
	if s.clickHouse != nil {
		return s.queryInsightsClickHouse(ctx, req)
	}
	if s.duckDB == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Insights requires dual-write (--clickhouse or --duckdb) to be enabled")
	}

	start = time.Now()

	if sc, ok, err := insights.TryShortCircuit(req.Query); ok {
		if err != nil {
			insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusMetaError, "", 0)
			if verr, ok := errors.AsType[*insights.ValidationError](err); ok {
				return queryInsightsDiagnosticResponse(verr.Diagnostic(), req.Query), nil
			}
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, err.Error())
		}
		resp, err = s.toQueryInsightsResponse(nil, sc.Result, &apiv2.InsightsQueryInfo{Tables: sc.Tables})
		if err != nil {
			insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusInternalError, "", 0)
			return nil, err
		}
		insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusMeta, "", len(sc.Result.Rows))
		return resp, nil
	}

	// consts.DevServerAccountID/EnvID, matching every other apiv2 endpoint
	// (endpoints.go's FetchAccount/FetchEnv) and the GQL resolver -- this
	// service has no per-request, auth-derived account/env ID today.
	tr, err := transpileInsights(req.Query, consts.DevServerAccountID, consts.DevServerEnvID)
	if err != nil {
		if verr, ok := errors.AsType[*insights.ValidationError](err); ok {
			insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusValidationError, "", 0)
			return queryInsightsDiagnosticResponse(verr.Diagnostic(), req.Query), nil
		}
		insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusParseError, "", 0)
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorValidationError, err.Error())
	}

	result, err := executeInsights(ctx, s.duckDB, tr)
	if err != nil {
		insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusExecutionError, tr.PrimaryTable, 0)
		if eerr, ok := errors.AsType[*insights.ExecutionError](err); ok {
			return queryInsightsDiagnosticResponse(insights.ExecutionDiagnostic(eerr), req.Query), nil
		}
		return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, err.Error())
	}

	info := &apiv2.InsightsQueryInfo{Tables: tr.Tables, Limited: tr.Limited}
	if tr.PrimaryTable != "" {
		info.PrimaryTable = &tr.PrimaryTable
	}
	// Built before recording metrics: converting a row can still fail (e.g.
	// a NaN json.Marshal can't encode), which isn't a successful query.
	resp, err = s.toQueryInsightsResponse(tr.Diagnostics, result, info)
	if err != nil {
		insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusInternalError, tr.PrimaryTable, 0)
		return nil, err
	}
	insights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, insights.QueryStatusOK, tr.PrimaryTable, len(result.Rows))
	return resp, nil
}

// ListInsightsTables backs GET /v2/insights/tables, describing the same six
// logical tables QueryInsights validates against. Unlike QueryInsights,
// this never touches the database -- AllTableSchemas() is a static registry,
// the same source of truth DESCRIBE/SHOW TABLES short-circuit from -- so this
// works even without dual-write enabled. Defaults to the ClickHouse schema
// unless DuckDB is the active backend.
func (s *Service) ListInsightsTables(ctx context.Context, req *apiv2.ListInsightsTablesRequest) (*apiv2.ListInsightsTablesResponse, error) {
	if result := s.rateLimiter.CheckRateLimit(ctx, apiv2.V2_ListInsightsTables_FullMethodName); result.Limited {
		return nil, s.base.NewError(http.StatusTooManyRequests, apiv2base.ErrorRateLimited,
			"API rate limit exceeded. The request was rejected and no tables were fetched.")
	}
	if s.clickHouse == nil && s.duckDB != nil {
		schemas := insights.AllTableSchemas()
		tables := make([]*apiv2.InsightsTable, len(schemas))
		for i, schema := range schemas {
			tables[i] = toInsightsTable(schema)
		}
		return &apiv2.ListInsightsTablesResponse{
			Data:     tables,
			Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
		}, nil
	}
	schemas := chinsights.AllTableSchemas()
	tables := make([]*apiv2.InsightsTable, len(schemas))
	for i, schema := range schemas {
		tables[i] = toCHInsightsTable(schema)
	}
	return &apiv2.ListInsightsTablesResponse{
		Data:     tables,
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
	}, nil
}

// QueryInsightsPrompt would generate an Insights SQL query from a natural
// language prompt. No such capability exists anywhere in this codebase yet
// (no LLM integration backs pkg/duckdb/insights) -- unlike QueryInsights/
// ListInsightsTables, there's nothing here to wire up, so this stays a
// stub until that capability exists.
func (s *Service) QueryInsightsPrompt(ctx context.Context, req *apiv2.QueryInsightsPromptRequest) (*apiv2.QueryInsightsPromptResponse, error) {
	return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Insights not implemented in OSS")
}

// ListInsightsEventSchemas would list every ingested event type's inferred
// JSON schema. pkg/duckdb/insights has no event-schema-catalog concept --
// it exposes six fixed logical tables (including a passthrough "events"
// table), not per-event-type schema inference -- so this stays a stub
// until that capability exists.
func (s *Service) ListInsightsEventSchemas(ctx context.Context, req *apiv2.ListInsightsEventSchemasRequest) (*apiv2.ListInsightsEventSchemasResponse, error) {
	return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented, "Insights not implemented in OSS")
}

func (s *Service) toQueryInsightsResponse(diagnostics []insights.Diagnostic, result *insights.Result, info *apiv2.InsightsQueryInfo) (*apiv2.QueryInsightsResponse, error) {
	columns := make([]*apiv2.InsightsOutputColumn, len(result.Columns))
	for i, c := range result.Columns {
		columns[i] = &apiv2.InsightsOutputColumn{
			Name:      c.Name,
			Type:      toInsightsOutputColumnType(c.Type),
			PathHints: toInsightsPathHints(c.PathHints),
		}
	}
	if info.Tables == nil {
		info.Tables = []string{}
	}

	rows := make([]*apiv2.InsightsRow, len(result.Rows))
	for i, row := range result.Rows {
		r, err := toInsightsRow(row)
		if err != nil {
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError,
				fmt.Sprintf("Unable to encode Insights row %d: %s", i, err))
		}
		rows[i] = r
	}

	diags := make([]*apiv2.InsightsDiagnostic, len(diagnostics))
	for i, d := range diagnostics {
		diags[i] = toInsightsDiagnostic(d, "")
	}

	return &apiv2.QueryInsightsResponse{
		Data: &apiv2.QueryInsightsData{
			Columns:     columns,
			Rows:        rows,
			Diagnostics: diags,
			Info:        info,
		},
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
	}, nil
}

// queryInsightsDiagnosticResponse mirrors the GQL resolver's
// emptyInsightsResultWithDiagnostic: a query that fails validation or
// execution still gets a normal response, with empty columns/rows and a
// single fatal diagnostic in its place. query is the original request text,
// used to slice out the diagnostic's context snippet.
func queryInsightsDiagnosticResponse(d insights.Diagnostic, query string) *apiv2.QueryInsightsResponse {
	return &apiv2.QueryInsightsResponse{
		Data: &apiv2.QueryInsightsData{
			Columns:     []*apiv2.InsightsOutputColumn{},
			Rows:        []*apiv2.InsightsRow{},
			Diagnostics: []*apiv2.InsightsDiagnostic{toInsightsDiagnostic(d, query)},
			Info:        &apiv2.InsightsQueryInfo{Tables: []string{}},
		},
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
	}
}

func toInsightsRow(row []any) (*apiv2.InsightsRow, error) {
	values := make([]*structpb.Value, len(row))
	for i, v := range row {
		pv, err := driverValueToProtoValue(v)
		if err != nil {
			return nil, fmt.Errorf("converting column %d: %w", i, err)
		}
		values[i] = pv
	}
	return &apiv2.InsightsRow{Values: values}, nil
}

// driverValueToProtoValue converts one decoded DuckDB cell (execute.go's
// Result.Rows) into a structpb.Value via a JSON round trip of
// insights.JSONSafeValue's encoding -- the same encoding the GQL resolver
// returns, so both agree on non-finite floats ("NaN", "Infinity",
// "-Infinity") and integers past 2^53 (decimal strings). The driver can
// return types structpb.NewValue doesn't accept directly (e.g. time.Time),
// but every one of them already has a JSON encoding, so round-tripping
// reuses that instead of hand-rolling a second conversion per driver type.
func driverValueToProtoValue(v any) (*structpb.Value, error) {
	raw, err := json.Marshal(insights.JSONSafeValue(v))
	if err != nil {
		return nil, fmt.Errorf("marshaling value: %w", err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("unmarshaling value: %w", err)
	}
	return structpb.NewValue(decoded)
}

// toInsightsPathHints mirrors the GQL resolver's toGQLPathHints: every
// hint found at any JSON sub-path of a column (an empty path is the
// column's own whole-value hint), skipping HintNone defensively.
func toInsightsPathHints(hints []insights.PathHint) []*apiv2.InsightsPathHint {
	out := make([]*apiv2.InsightsPathHint, 0, len(hints))
	for _, ph := range hints {
		hint := toInsightsColumnHint(ph.Hint)
		if hint == apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_UNSPECIFIED {
			continue
		}
		path := make([]*apiv2.InsightsPathSegment, len(ph.Path))
		for i, seg := range ph.Path {
			path[i] = &apiv2.InsightsPathSegment{Wildcard: seg.Wildcard}
			if !seg.Wildcard {
				path[i].Key = new(seg.Key)
			}
		}
		out = append(out, &apiv2.InsightsPathHint{Path: path, Hint: hint})
	}
	return out
}

func toInsightsColumnHint(h insights.ColumnHint) apiv2.InsightsColumnHint {
	switch h {
	case insights.HintAppID:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_APP_ID
	case insights.HintFunctionID:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_FUNCTION_ID
	case insights.HintRunID:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_RUN_ID
	case insights.HintEventID:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_EVENT_ID
	case insights.HintSession:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_SESSION
	default:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_UNSPECIFIED
	}
}

func toInsightsOutputColumnType(t insights.ColumnType) apiv2.InsightsOutputColumnType {
	switch t {
	case insights.ColumnTypeString:
		return apiv2.InsightsOutputColumnType_STRING
	case insights.ColumnTypeNumber:
		return apiv2.InsightsOutputColumnType_NUMBER
	case insights.ColumnTypeBoolean:
		return apiv2.InsightsOutputColumnType_BOOLEAN
	case insights.ColumnTypeDatetime:
		return apiv2.InsightsOutputColumnType_DATETIME
	case insights.ColumnTypeJSON:
		return apiv2.InsightsOutputColumnType_COMPLEX
	default:
		return apiv2.InsightsOutputColumnType_VALUE_TYPE_UNSPECIFIED
	}
}

func toInsightsDiagnosticSeverity(s insights.DiagnosticSeverity) apiv2.InsightsDiagnosticSeverity {
	switch s {
	case insights.DiagnosticError:
		return apiv2.InsightsDiagnosticSeverity_ERROR
	case insights.DiagnosticWarning:
		return apiv2.InsightsDiagnosticSeverity_WARNING
	default:
		return apiv2.InsightsDiagnosticSeverity_INFO
	}
}

// toInsightsDiagnostic converts one insights.Diagnostic into its apiv2
// wire shape. query is the original request text the diagnostic's
// Start/End offsets index into, used to slice out its context snippet --
// "" (no snippet) for a diagnostic with no meaningful source text to slice
// (a short-circuited DESCRIBE/SHOW TABLES query never produces one).
func toInsightsDiagnostic(d insights.Diagnostic, query string) *apiv2.InsightsDiagnostic {
	start, end := d.Start.Offset, d.End.Offset
	var position *apiv2.InsightsDiagnosticPosition
	if query != "" && start >= 0 && end >= start && end <= len(query) {
		position = &apiv2.InsightsDiagnosticPosition{
			Start:   int32(start),
			End:     int32(end),
			Context: query[start:end],
		}
	}
	return &apiv2.InsightsDiagnostic{
		Severity: toInsightsDiagnosticSeverity(d.Severity),
		Code:     d.Code,
		Message:  d.Message,
		Position: position,
	}
}

func toInsightsTable(schema insights.TableSchema) *apiv2.InsightsTable {
	columns := make([]*apiv2.InsightsTableColumn, len(schema.Columns))
	for i, c := range schema.Columns {
		columns[i] = &apiv2.InsightsTableColumn{
			Name:        c.Name,
			Description: c.Description,
			Type:        c.Type.String(),
		}
	}
	return &apiv2.InsightsTable{
		Name:        schema.Name,
		Description: schema.Description,
		Columns:     columns,
	}
}

func (s *Service) queryInsightsClickHouse(ctx context.Context, req *apiv2.QueryInsightsRequest) (resp *apiv2.QueryInsightsResponse, err error) {
	if s.clickHouse.ReadOnly == nil {
		return nil, s.base.NewError(http.StatusNotImplemented, apiv2base.ErrorNotImplemented,
			"Insights in remote/cloud ClickHouse mode requires --clickhouse-readonly-dsn pointing to a dedicated read-only user (e.g. inngest_insights)")
	}
	start := time.Now()

	defer func() {
		if r := recover(); r != nil {
			logger.StdlibLogger(ctx).Error("insights: recovered panic running clickhouse query",
				"panic", r, "stack", string(debug.Stack()))
			chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusInternalError, "", 0)
			resp, err = nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError,
				"Internal error running the Insights query.")
		}
	}()

	if sc, ok, err := chinsights.TryShortCircuit(req.Query); ok {
		if err != nil {
			chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusMetaError, "", 0)
			if verr, ok := errors.AsType[*chinsights.ValidationError](err); ok {
				return queryCHInsightsDiagnosticResponse(verr.Diagnostic(), req.Query), nil
			}
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, err.Error())
		}
		resp, err = s.toCHQueryInsightsResponse(nil, sc.Result, &apiv2.InsightsQueryInfo{Tables: sc.Tables}, "")
		if err != nil {
			chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusInternalError, "", 0)
			return nil, err
		}
		chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusMeta, "", len(sc.Result.Rows))
		return resp, nil
	}

	tr, err := chinsights.Transpile(req.Query, consts.DevServerAccountID, consts.DevServerEnvID)
	if err != nil {
		if verr, ok := errors.AsType[*chinsights.ValidationError](err); ok {
			chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusValidationError, "", 0)
			return queryCHInsightsDiagnosticResponse(verr.Diagnostic(), req.Query), nil
		}
		chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusParseError, "", 0)
		return nil, s.base.NewError(http.StatusBadRequest, apiv2base.ErrorValidationError, err.Error())
	}

	result, err := chinsights.Execute(ctx, s.clickHouse.ReadOnly, s.clickHouse.CancelQuery, tr)
	if err != nil {
		chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusExecutionError, tr.PrimaryTable, 0)
		if eerr, ok := errors.AsType[*chinsights.ExecutionError](err); ok {
			return queryCHInsightsDiagnosticResponse(chinsights.ExecutionDiagnostic(eerr), req.Query), nil
		}
		return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError, err.Error())
	}

	info := &apiv2.InsightsQueryInfo{Tables: tr.Tables, Limited: tr.Limited}
	if tr.PrimaryTable != "" {
		info.PrimaryTable = &tr.PrimaryTable
	}
	resp, err = s.toCHQueryInsightsResponse(tr.Diagnostics, result, info, req.Query)
	if err != nil {
		chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusInternalError, tr.PrimaryTable, 0)
		return nil, err
	}
	chinsights.RecordQueryMetrics(ctx, insightsMetricsPkgName, start, chinsights.QueryStatusOK, tr.PrimaryTable, len(result.Rows))
	return resp, nil
}

func (s *Service) toCHQueryInsightsResponse(diagnostics []chinsights.Diagnostic, result *chinsights.Result, info *apiv2.InsightsQueryInfo, query string) (*apiv2.QueryInsightsResponse, error) {
	columns := make([]*apiv2.InsightsOutputColumn, len(result.Columns))
	for i, c := range result.Columns {
		columns[i] = &apiv2.InsightsOutputColumn{
			Name:      c.Name,
			Type:      toCHInsightsOutputColumnType(c.Type),
			PathHints: toCHInsightsPathHints(c.PathHints),
		}
	}
	if info.Tables == nil {
		info.Tables = []string{}
	}

	rows := make([]*apiv2.InsightsRow, len(result.Rows))
	for i, row := range result.Rows {
		r, err := toCHInsightsRow(row)
		if err != nil {
			return nil, s.base.NewError(http.StatusInternalServerError, apiv2base.ErrorInternalError,
				fmt.Sprintf("Unable to encode Insights row %d: %s", i, err))
		}
		rows[i] = r
	}

	diags := make([]*apiv2.InsightsDiagnostic, len(diagnostics))
	for i, d := range diagnostics {
		diags[i] = toCHInsightsDiagnostic(d, query)
	}

	return &apiv2.QueryInsightsResponse{
		Data: &apiv2.QueryInsightsData{
			Columns:     columns,
			Rows:        rows,
			Diagnostics: diags,
			Info:        info,
		},
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
	}, nil
}

func queryCHInsightsDiagnosticResponse(d chinsights.Diagnostic, query string) *apiv2.QueryInsightsResponse {
	return &apiv2.QueryInsightsResponse{
		Data: &apiv2.QueryInsightsData{
			Columns:     []*apiv2.InsightsOutputColumn{},
			Rows:        []*apiv2.InsightsRow{},
			Diagnostics: []*apiv2.InsightsDiagnostic{toCHInsightsDiagnostic(d, query)},
			Info:        &apiv2.InsightsQueryInfo{Tables: []string{}},
		},
		Metadata: &apiv2.ResponseMetadata{FetchedAt: timestamppb.Now()},
	}
}

func toCHInsightsRow(row []any) (*apiv2.InsightsRow, error) {
	values := make([]*structpb.Value, len(row))
	for i, v := range row {
		raw, err := json.Marshal(chinsights.JSONSafeValue(v))
		if err != nil {
			return nil, fmt.Errorf("converting column %d: marshaling value: %w", i, err)
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return nil, fmt.Errorf("converting column %d: unmarshaling value: %w", i, err)
		}
		pv, err := structpb.NewValue(decoded)
		if err != nil {
			return nil, fmt.Errorf("converting column %d: %w", i, err)
		}
		values[i] = pv
	}
	return &apiv2.InsightsRow{Values: values}, nil
}

func toCHInsightsPathHints(hints []chinsights.PathHint) []*apiv2.InsightsPathHint {
	out := make([]*apiv2.InsightsPathHint, 0, len(hints))
	for _, ph := range hints {
		hint := toCHInsightsColumnHint(ph.Hint)
		if hint == apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_UNSPECIFIED {
			continue
		}
		path := make([]*apiv2.InsightsPathSegment, len(ph.Path))
		for i, seg := range ph.Path {
			path[i] = &apiv2.InsightsPathSegment{Wildcard: seg.Wildcard}
			if !seg.Wildcard {
				path[i].Key = new(seg.Key)
			}
		}
		out = append(out, &apiv2.InsightsPathHint{Path: path, Hint: hint})
	}
	return out
}

func toCHInsightsColumnHint(h chinsights.ColumnHint) apiv2.InsightsColumnHint {
	switch h {
	case chinsights.HintAppID:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_APP_ID
	case chinsights.HintFunctionID:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_FUNCTION_ID
	case chinsights.HintRunID:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_RUN_ID
	case chinsights.HintEventID:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_EVENT_ID
	case chinsights.HintSession:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_SESSION
	default:
		return apiv2.InsightsColumnHint_INSIGHTS_COLUMN_HINT_UNSPECIFIED
	}
}

func toCHInsightsOutputColumnType(t chinsights.ColumnType) apiv2.InsightsOutputColumnType {
	switch t {
	case chinsights.ColumnTypeString:
		return apiv2.InsightsOutputColumnType_STRING
	case chinsights.ColumnTypeNumber:
		return apiv2.InsightsOutputColumnType_NUMBER
	case chinsights.ColumnTypeBoolean:
		return apiv2.InsightsOutputColumnType_BOOLEAN
	case chinsights.ColumnTypeDatetime:
		return apiv2.InsightsOutputColumnType_DATETIME
	case chinsights.ColumnTypeJSON:
		return apiv2.InsightsOutputColumnType_COMPLEX
	default:
		return apiv2.InsightsOutputColumnType_VALUE_TYPE_UNSPECIFIED
	}
}

func toCHInsightsDiagnosticSeverity(s chinsights.DiagnosticSeverity) apiv2.InsightsDiagnosticSeverity {
	switch s {
	case chinsights.DiagnosticError:
		return apiv2.InsightsDiagnosticSeverity_ERROR
	case chinsights.DiagnosticWarning:
		return apiv2.InsightsDiagnosticSeverity_WARNING
	default:
		return apiv2.InsightsDiagnosticSeverity_INFO
	}
}

func toCHInsightsDiagnostic(d chinsights.Diagnostic, query string) *apiv2.InsightsDiagnostic {
	start, end := d.Start.Offset, d.End.Offset
	var position *apiv2.InsightsDiagnosticPosition
	if query != "" && start >= 0 && end >= start && end <= len(query) {
		position = &apiv2.InsightsDiagnosticPosition{
			Start:   int32(start),
			End:     int32(end),
			Context: query[start:end],
		}
	}
	return &apiv2.InsightsDiagnostic{
		Severity: toCHInsightsDiagnosticSeverity(d.Severity),
		Code:     d.Code,
		Message:  d.Message,
		Position: position,
	}
}

func toCHInsightsTable(schema chinsights.TableSchema) *apiv2.InsightsTable {
	columns := make([]*apiv2.InsightsTableColumn, len(schema.Columns))
	for i, c := range schema.Columns {
		columns[i] = &apiv2.InsightsTableColumn{
			Name:        c.Name,
			Description: c.Description,
			Type:        c.Type.String(),
		}
	}
	return &apiv2.InsightsTable{
		Name:        schema.Name,
		Description: schema.Description,
		Columns:     columns,
	}
}
