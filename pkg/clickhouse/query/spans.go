package query

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/inngest/inngest/pkg/tracing/metadata"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
)

const spanSelectCols = `span_id, trace_id, parent_span_id, start_time, end_time, name,
	attributes, run_id, app_id, function_id,
	toUInt8(NOT isNull(output) OR NOT isNull(error) OR NOT isNull(input)) AS has_io`

// GetSpansByRunID builds the run's span tree from run_trace_spans and
// attaches folded per-span metadata from run_metadata (partition-pruned by
// runID.Time()).
//
// run_metadata is read instead of the `metadata` rollup table because
// metadata_mv blanks out span_id for run/step/step_attempt scopes (keeping it
// only for extended_trace), whereas GetSpansByRunID attaches metadata to each
// span by exact span_id. Grouping run_metadata by
// (span_id, normalized_scope, is_user, kind) with argMax(..., (created_at, values))
// matches metadata_mv's maxMap tie-breaking identically.
func (m *Manager) GetSpansByRunID(ctx context.Context, runID ulid.ULID) (*cqrs.OtelSpan, error) {
	accountID, envID, err := m.requireTenant()
	if err != nil {
		return nil, err
	}

	var where []string
	var args []any
	if ts := runID.Time(); ts > 0 {
		where = append(where, "toYearWeek(run_queued_at) = toYearWeek(fromUnixTimestamp64Milli(?))")
		args = append(args, int64(ts))
	}
	where = append(where, "account_id = ?", "env_id = ?", "run_id = ?")
	args = append(args, accountID.String(), envID.String(), runID.String())

	const outerSpanSelectCols = `span_id, trace_id, parent_span_id, start_time, end_time, name,
	attributes, run_id, app_id, function_id, has_io`

	// Deduplicate per span_id in SQL using the same canonical precedence as
	// GetSpanOutput (end_time DESC, ingested_at DESC) before ordering by
	// start_time ASC for tree construction, so duplicate revisions on equal
	// start_time are deterministic and obsolete parent_span_id values cannot
	// leak into parentOf.
	spanQuery := fmt.Sprintf(`
SELECT %s
FROM (
  SELECT %s, ingested_at
  FROM run_trace_spans
  WHERE %s
  ORDER BY end_time DESC, ingested_at DESC
  LIMIT 1 BY span_id
)
ORDER BY start_time ASC, span_id ASC`,
		outerSpanSelectCols, spanSelectCols, strings.Join(where, " AND "),
	)
	rows, err := m.conn.Query(ctx, spanQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying spans by run ID: %w", err)
	}
	defer rows.Close()

	byID := make(map[string]*cqrs.OtelSpan)
	parentOf := make(map[string]string)
	var order []string

	for rows.Next() {
		span, parentSpanID, err := scanSpan(ctx, rows)
		if err != nil {
			return nil, fmt.Errorf("chquery: scanning span row: %w", err)
		}
		order = append(order, span.SpanID)
		byID[span.SpanID] = span
		if parentSpanID != "" {
			parentOf[span.SpanID] = parentSpanID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading span rows: %w", err)
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("chquery: no spans found for run %s", runID)
	}

	if err := m.attachRunMetadata(ctx, accountID, envID, runID, byID); err != nil {
		return nil, err
	}

	var candidates []rootCandidate
	for _, id := range order {
		span := byID[id]
		if parentID, ok := parentOf[id]; ok {
			if parent, ok := byID[parentID]; ok {
				parent.Children = append(parent.Children, span)
				continue
			}
			// Orphaned, not rootless: parent_span_id is set but that row
			// hasn't landed yet (e.g. a still-running function's true root
			// span isn't written until OnFunctionFinished). Kept as a
			// fallback candidate — a genuinely rootless span always wins.
			candidates = append(candidates, rootCandidate{span: span})
			continue
		}
		candidates = append(candidates, rootCandidate{span: span, genuineRoot: true})
	}

	root, genuine := selectRootSpan(candidates)
	if root == nil {
		return nil, fmt.Errorf("chquery: no root span found for run %s", runID)
	}
	if !genuine {
		// While a run is still in-flight, the true executor.run root hasn't
		// been written yet, so executor.run.started/queued and any completed
		// or waiting steps all share the same unresolved parent_span_id.
		// Promote the selected fallback span to a proper root and reparent all
		// non-lifecycle orphaned spans under it in start_time order so running
		// traces never hide their steps or report dangling parent_span_ids.
		root.ParentSpanID = nil
		for _, c := range candidates {
			if c.span == root {
				continue
			}
			if c.span.Name == tracingv3.SpanNameRunQueued || c.span.Name == tracingv3.SpanNameRunStarted {
				continue
			}
			parentID := root.SpanID
			c.span.ParentSpanID = &parentID
			root.Children = append(root.Children, c.span)
		}
	}
	return root, nil
}

// attachRunMetadata folds run_metadata rows for runID by
// (span_id, normalized_scope, is_user, kind) and attaches each entry to its
// corresponding span in byID.
func (m *Manager) attachRunMetadata(ctx context.Context, accountID, envID uuid.UUID, runID ulid.ULID, byID map[string]*cqrs.OtelSpan) error {
	var where []string
	var args []any
	if ts := runID.Time(); ts > 0 {
		where = append(where, "toYearWeek(run_queued_at) = toYearWeek(fromUnixTimestamp64Milli(?))")
		args = append(args, int64(ts))
	}
	where = append(where, "account_id = ?", "env_id = ?", "run_id = ?")
	args = append(args, accountID.String(), envID.String(), runID.String())

	metaQuery := fmt.Sprintf(`
SELECT
  span_id,
  argMax(scope, (created_at, values)) AS latest_scope,
  kind,
  is_user,
  argMax(values, (created_at, values)) AS latest_values,
  max(created_at) AS latest_created_at
FROM run_metadata
WHERE %s
GROUP BY span_id, if(scope = 'step_attempt', 'step', scope), is_user, kind
ORDER BY latest_created_at ASC, span_id ASC, kind ASC, is_user ASC`,
		strings.Join(where, " AND "),
	)
	rows, err := m.conn.Query(ctx, metaQuery, args...)
	if err != nil {
		return fmt.Errorf("chquery: querying run metadata: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			spanID    string
			scopeStr  string
			kind      string
			isUser    bool
			valuesRaw string
			createdAt time.Time
		)
		if err := rows.Scan(&spanID, &scopeStr, &kind, &isUser, &valuesRaw, &createdAt); err != nil {
			return fmt.Errorf("chquery: scanning run metadata row: %w", err)
		}
		span, ok := byID[spanID]
		if !ok {
			continue
		}
		scope, err := enums.MetadataScopeString(scopeStr)
		if err != nil {
			return fmt.Errorf("chquery: parsing metadata.scope %q: %w", scopeStr, err)
		}
		values, err := parseRawJSONObject(valuesRaw, "metadata.values")
		if err != nil {
			logger.StdlibLogger(ctx).Warn(
				"chquery: skipping run metadata row with malformed JSON",
				"run_id", runID.String(),
				"span_id", spanID,
				"kind", kind,
				"error", err,
			)
			continue
		}
		span.Metadata = append(span.Metadata, &cqrs.SpanMetadata{
			Scope:     scope,
			Kind:      metadata.Kind(kind),
			IsUser:    isUser,
			Values:    metadata.Values(values),
			UpdatedAt: createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("chquery: reading run metadata rows: %w", err)
	}
	return nil
}

type rootCandidate struct {
	span *cqrs.OtelSpan
	// genuineRoot is true when parent_span_id was empty outright, not
	// merely unresolved.
	genuineRoot bool
}

// selectRootSpan picks the run's root from every span with no resolvable
// parent. A genuinely rootless span always wins. Before a run finishes,
// none exists yet, so deterministically prefer executor.run.started over
// executor.run.queued instead.
func selectRootSpan(candidates []rootCandidate) (*cqrs.OtelSpan, bool) {
	var started, queued, first *cqrs.OtelSpan
	for _, c := range candidates {
		if c.genuineRoot {
			return c.span, true
		}
		if first == nil {
			first = c.span
		}
		switch c.span.Name {
		case tracingv3.SpanNameRunStarted:
			if started == nil {
				started = c.span
			}
		case tracingv3.SpanNameRunQueued:
			if queued == nil {
				queued = c.span
			}
		}
	}
	if started != nil {
		return started, false
	}
	if queued != nil {
		return queued, false
	}
	return first, false
}

// GetSpanOutput backs Query.RunTraceSpanOutputByID's preview path.
// output/error/input are stored directly on run_trace_spans, already split at
// write time, so this is a partition-pruned (run_id, span_id) lookup.
func (m *Manager) GetSpanOutput(ctx context.Context, id cqrs.SpanIdentifier) (*cqrs.SpanOutput, error) {
	if id.SpanID == "" {
		return nil, fmt.Errorf("span ID is required to retrieve output")
	}
	if id.RunID == "" {
		return nil, fmt.Errorf("run ID is required to retrieve span output")
	}
	accountID, envID, ok, err := m.resolveTenant(id.AccountID, id.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &cqrs.SpanOutput{}, nil
	}

	ids := []string{id.SpanID}
	if id.InputSpanID != nil && *id.InputSpanID != "" && *id.InputSpanID != id.SpanID {
		ids = append(ids, *id.InputSpanID)
	}

	var where []string
	var args []any
	if parsed, err := ulid.Parse(id.RunID); err == nil && parsed.Time() > 0 {
		where = append(where, "toYearWeek(run_queued_at) = toYearWeek(fromUnixTimestamp64Milli(?))")
		args = append(args, int64(parsed.Time()))
	}
	where = append(where, "account_id = ?", "env_id = ?", "run_id = ?", fmt.Sprintf("span_id IN (%s)", makePlaceholders(len(ids))))
	args = append(args, accountID.String(), envID.String(), id.RunID)
	for _, sid := range ids {
		args = append(args, sid)
	}

	var orderLimit string
	if len(ids) == 1 {
		orderLimit = "ORDER BY end_time DESC, ingested_at DESC\nLIMIT 1"
	} else {
		// Apply InputSpanID first, then SpanID last so SpanID's columns win
		// while still selecting deterministically per span_id.
		orderLimit = "ORDER BY if(span_id = ?, 1, 0) ASC, end_time DESC, ingested_at DESC\nLIMIT 1 BY span_id"
		args = append(args, id.SpanID)
	}

	query := fmt.Sprintf(`
SELECT
  output AS output_json,
  error AS error_json,
  input AS input_json
FROM run_trace_spans
WHERE %s
%s`,
		strings.Join(where, " AND "),
		orderLimit,
	)
	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying span output: %w", err)
	}
	defer rows.Close()

	so := &cqrs.SpanOutput{}
	for rows.Next() {
		var outputJSON, errorJSON, inputJSON *string
		if err := rows.Scan(&outputJSON, &errorJSON, &inputJSON); err != nil {
			return nil, fmt.Errorf("chquery: scanning span output row: %w", err)
		}
		cqrs.ApplySpanOutputColumns(
			so,
			nullableJSONBytes(outputJSON),
			nullableJSONBytes(errorJSON),
			nullableJSONBytes(inputJSON),
		)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading span output rows: %w", err)
	}
	return so, nil
}

// GetStepSpanByStepID returns the step span matching (runID, stepID) from
// run_trace_spans, preferring a finalized executor.step span over
// discovery / pause_started markers, and attaches any span metadata.
func (m *Manager) GetStepSpanByStepID(ctx context.Context, runID ulid.ULID, stepID string, accountID, workspaceID uuid.UUID) (*cqrs.OtelSpan, error) {
	acct, env, ok, err := m.resolveTenant(accountID, workspaceID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("chquery: step span not found for run %s step %s: %w", runID, stepID, sql.ErrNoRows)
	}

	var where []string
	var args []any
	if ts := runID.Time(); ts > 0 {
		where = append(where, "toYearWeek(run_queued_at) = toYearWeek(fromUnixTimestamp64Milli(?))")
		args = append(args, int64(ts))
	}
	where = append(
		where,
		"account_id = ?",
		"env_id = ?",
		"run_id = ?",
		"name IN (?, ?, ?)",
		"attributes[?] = ?",
	)
	args = append(
		args,
		acct.String(),
		env.String(),
		runID.String(),
		meta.SpanNameStep,
		meta.SpanNameStepDiscovery,
		tracingv3.SpanNameStepPauseStarted,
		meta.Attrs.StepID.Key(),
		stepID,
	)

	// Prefer finalized executor.step spans over discovery / pause_started
	// markers, and among finalized attempts select the latest attempt (falling
	// back to latest end_time / ingested_at) so retried steps that eventually
	// succeed return the final Completed span instead of an earlier Errored one.
	query := fmt.Sprintf(`
SELECT %s
FROM run_trace_spans
WHERE %s
ORDER BY
  if(name = ?, 0, 1) ASC,
  coalesce(toInt64OrNull(attributes[?]), -1) DESC,
  end_time DESC,
  ingested_at DESC
LIMIT 1`,
		spanSelectCols, strings.Join(where, " AND "),
	)
	args = append(args, meta.SpanNameStep, meta.Attrs.StepAttempt.Key())

	rows, err := m.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("chquery: querying step span by step ID: %w", err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("chquery: reading step span row: %w", err)
		}
		return nil, fmt.Errorf("chquery: step span not found for run %s step %s: %w", runID, stepID, sql.ErrNoRows)
	}
	span, _, err := scanSpan(ctx, rows)
	if err != nil {
		return nil, fmt.Errorf("chquery: scanning step span row: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chquery: reading step span rows: %w", err)
	}

	if err := m.attachRunMetadata(ctx, acct, env, runID, map[string]*cqrs.OtelSpan{span.SpanID: span}); err != nil {
		return nil, err
	}
	return span, nil
}

// scanSpan scans one row matching spanSelectCols into a *cqrs.OtelSpan.
func scanSpan(ctx context.Context, rows chdriver.Rows) (span *cqrs.OtelSpan, parentSpanID string, err error) {
	var (
		spanID       string
		traceID      string
		rawParentID  *string
		startTime    time.Time
		endTime      time.Time
		name         string
		rawAttrs     map[string]string
		rawRunID     string
		appID        uuid.UUID
		functionID   uuid.UUID
		hasIO        uint8
	)
	if err := rows.Scan(
		&spanID, &traceID, &rawParentID, &startTime, &endTime, &name,
		&rawAttrs, &rawRunID, &appID, &functionID, &hasIO,
	); err != nil {
		return nil, "", err
	}

	runID, err := parseULID(rawRunID, "run_id")
	if err != nil {
		return nil, "", err
	}

	parentSpanID = nullableString(rawParentID)
	newSpan := &cqrs.OtelSpan{
		RawOtelSpan: cqrs.RawOtelSpan{
			Name:       name,
			SpanID:     spanID,
			TraceID:    traceID,
			StartTime:  startTime,
			EndTime:    endTime,
			Attributes: attributesMapToAny(rawAttrs),
		},
		RunID:      runID,
		AppID:      appID,
		FunctionID: functionID,
	}
	if parentSpanID != "" {
		newSpan.ParentSpanID = &parentSpanID
	}

	if err := cqrs.ApplyExtractedSpanAttributes(ctx, newSpan); err != nil {
		return nil, "", err
	}

	if hasIO != 0 {
		preview := true
		id := cqrs.SpanIdentifier{RunID: runID.String(), SpanID: spanID, Preview: &preview}
		encoded, err := id.Encode()
		if err != nil {
			return nil, "", fmt.Errorf("chquery: encoding span output ID: %w", err)
		}
		newSpan.OutputID = &encoded
	}

	return newSpan, parentSpanID, nil
}
