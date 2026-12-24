// experiments.go holds the Experiments domain's registry entries, the ClickHouse
// OSS counterpart of Cloud's pkg/applogic/experiments. It reads the experiment
// assignments and scores Inngest records in `run_metadata` with fixed SQL and
// bound args so nothing about a score name ever reaches the SQL text.
//
// An experiment's assignment and its scores are Inngest metadata on the same
// span: group.experiment() writes kind `experiment` on its selection step, the
// executor stamps it on every step inside the variant callback, and a run
// scored against an experiment (scoreExperiment, POST .../scores w/ an
// experiment) gets it on the run itself. A score counts toward a variant only
// through that shared (run_id, span_id).
//
// A span can be in more than one experiment: a run scored against two has both
// on its span, and a nested experiment's selection step also gets the outer
// one's stamp. So a span's assignments are its latest emission per experiment
// name, and a score counts toward the experiment written last before it (the
// experiment is written right before its score), or the span's first if none
// was (a step scored before the executor stamps it). Kinds are stored w/o their
// inngest. prefix: `experiment`, `score.<name>`, or the legacy `score` kind
// keyed by name.
package dashboards

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
)

const (
	KeyExperiments = "experiments"
	KeyExperiment  = "experiment"
)

// defaultExperimentWindow is the window ListExperiments/GetExperiment read
// w/o a time range, the same default Sessions uses.
const defaultExperimentWindow = defaultSessionWindow

// experimentRunsSubquery returns a deduplicated (runs UNION ALL open_runs FINAL)
// subquery projecting (run_id, function_id, function_slug, app_id, app_name) for
// the tenant/window, optionally filtered to one function_id.
func experimentRunsSubquery(scope Scope, fnID uuid.UUID, args *[]any) string {
	accountID := scope.AccountID.String()
	envID := scope.EnvID.String()
	fromMs := scope.From.UnixMilli()
	toMs := scope.To.UnixMilli()

	buildArm := func(openArm bool) string {
		where := []string{
			"account_id = ?",
			"env_id = ?",
			"queued_at >= fromUnixTimestamp64Milli(?)",
			"queued_at < fromUnixTimestamp64Milli(?)",
		}
		*args = append(*args, accountID, envID, fromMs, toMs)
		if fnID != uuid.Nil {
			where = append(where, "function_id = ?")
			*args = append(*args, fnID.String())
		}
		if openArm {
			where = append(where, "ended_at IS NULL")
		}
		return strings.Join(where, " AND ")
	}

	closedWhere := buildArm(false)
	openWhere := buildArm(true)
	return fmt.Sprintf(`SELECT run_id, function_id, function_slug, app_id, app_name
  FROM (
    SELECT run_id, function_id, function_slug, app_id, app_name,
      toUInt8(0) AS _src, toUInt8(isNull(ended_at)) AS _is_open, ingested_at AS _ingested_at
    FROM runs
    WHERE %s
    UNION ALL
    SELECT run_id, function_id, function_slug, app_id, app_name,
      toUInt8(1) AS _src, toUInt8(isNull(ended_at)) AS _is_open, ingested_at AS _ingested_at
    FROM open_runs FINAL
    WHERE %s
  )
  ORDER BY _src ASC, _is_open ASC, _ingested_at DESC
  LIMIT 1 BY run_id`, closedWhere, openWhere)
}

func buildExperimentsSQL(scope Scope) (string, []any, error) {
	args := []any{
		scope.AccountID.String(),
		scope.EnvID.String(),
		scope.From.UnixMilli(),
		scope.To.UnixMilli(),
	}

	runsSQL := experimentRunsSubquery(scope, scope.FunctionID, &args)

	having := ""
	cur, err := decodeExperimentCursor(scope.Cursor)
	if err != nil {
		return "", nil, err
	}
	if cur != nil {
		curMs := cur.lastSeen.UnixMilli()
		fnID := cur.functionID.String()
		having = `
HAVING last_seen < fromUnixTimestamp64Milli(?)
  OR (last_seen = fromUnixTimestamp64Milli(?) AND (f.function_id < toUUID(?) OR (f.function_id = toUUID(?) AND s.name < ?)))`
		args = append(args, curMs, curMs, fnID, fnID, cur.name)
	}
	args = append(args, resolveLimit(scope.Limit)+1)

	query := fmt.Sprintf(`WITH latest AS (
  SELECT
    run_id,
    run_queued_at,
    values AS v,
    JSONExtractString(values, 'name') AS exp_name
  FROM run_metadata
  WHERE account_id = ?
    AND env_id = ?
    AND run_queued_at >= fromUnixTimestamp64Milli(?)
    AND run_queued_at < fromUnixTimestamp64Milli(?)
    AND NOT is_user
    AND kind = 'experiment'
  ORDER BY created_at DESC, values DESC
  LIMIT 1 BY run_id, span_id, exp_name
),
spans AS (
  SELECT
    run_id,
    run_queued_at,
    exp_name AS name,
    JSONExtractString(v, 'variant') AS variant,
    nullIf(JSONExtractString(v, 'selection_strategy'), '') AS selection_strategy,
    JSONType(v, 'available_variants') = 'Array' AS has_available_variants,
    if(
      JSONType(v, 'available_variants') = 'Array',
      arrayMap(x -> JSONExtractString(x), arrayFilter(x -> JSONType(x) = 'String', JSONExtractArrayRaw(v, 'available_variants'))),
      CAST([], 'Array(String)')
    ) AS available_variants
  FROM latest
  WHERE exp_name != '' AND JSONExtractString(v, 'variant') != ''
),
functions AS (
  %s
)
SELECT
  s.name AS name,
  f.function_id AS function_id,
  max(f.function_slug) AS function_slug,
  max(f.app_id) AS app_id,
  max(f.app_name) AS app_name,
  argMaxIf(s.selection_strategy, s.run_queued_at, s.selection_strategy IS NOT NULL) AS selection_strategy,
  argMaxIf(s.available_variants, s.run_queued_at, s.has_available_variants) AS available_variants,
  arraySort(groupUniqArray(s.variant)) AS observed_variants,
  uniqExact(s.run_id) AS total_runs,
  min(s.run_queued_at) AS first_seen,
  max(s.run_queued_at) AS last_seen
FROM spans AS s
INNER JOIN functions AS f USING (run_id)
GROUP BY s.name, f.function_id%s
ORDER BY last_seen DESC, f.function_id DESC, s.name DESC
LIMIT ?`, runsSQL, having)

	return query, args, nil
}

func buildExperimentSQL(scope Scope) (string, []any, error) {
	if scope.FunctionID == uuid.Nil || scope.ExperimentName == "" {
		return "", nil, invalidArgumentf("function id and experiment name are required")
	}

	args := []any{
		scope.AccountID.String(),
		scope.EnvID.String(),
		scope.From.UnixMilli(),
		scope.To.UnixMilli(),
	}

	runsSQL := experimentRunsSubquery(scope, scope.FunctionID, &args)

	// Bound args after `base` and `fn_runs`:
	// 1) `spans` WHERE name = ?
	// 2) `attributed_emissions` WHERE explicit experiment = ?
	// 3) `attributed_emissions` HAVING explicit experiment = ? OR step fallback = ?
	args = append(args, scope.ExperimentName, scope.ExperimentName, scope.ExperimentName, scope.ExperimentName)

	query := fmt.Sprintf(`WITH base AS (
  SELECT run_id, run_queued_at, span_id, scope, kind, created_at, values AS raw
  FROM run_metadata
  WHERE account_id = ?
    AND env_id = ?
    AND run_queued_at >= fromUnixTimestamp64Milli(?)
    AND run_queued_at < fromUnixTimestamp64Milli(?)
    AND NOT is_user
    AND (kind = 'experiment' OR kind = 'score' OR startsWith(kind, 'score.'))
),
fn_runs AS (
  %s
),
experiments AS (
  SELECT
    run_id,
    run_queued_at,
    span_id,
    created_at,
    raw,
    JSONExtractString(raw, 'name') AS name,
    JSONExtractString(raw, 'variant') AS variant
  FROM base
  WHERE kind = 'experiment'
    AND JSONExtractString(raw, 'name') != ''
    AND JSONExtractString(raw, 'variant') != ''
),
spans AS (
  SELECT
    run_id,
    run_queued_at,
    span_id,
    variant,
    JSONExtractString(raw, 'selection_strategy') AS selection_strategy,
    if(JSONType(raw, 'variant_weights') = 'Object', JSONExtractRaw(raw, 'variant_weights'), '') AS variant_weights,
    JSONType(raw, 'available_variants') = 'Array' AS is_selection
  FROM experiments
  WHERE name = ?
    AND run_id IN (SELECT run_id FROM fn_runs)
  ORDER BY created_at DESC, raw DESC
  LIMIT 1 BY run_id, span_id
),
attributed_emissions AS (
  SELECT
    sc.run_id AS run_id,
    sc.span_id AS span_id,
    sc.kind AS kind,
    sc.created_at AS created_at,
    sc.raw AS raw,
    JSONExtractString(sc.raw, 'experiment') != '' AS is_explicit
  FROM base AS sc
  INNER JOIN experiments AS e USING (run_id, span_id)
  WHERE sc.kind != 'experiment'
    AND (
      JSONExtractString(sc.raw, 'experiment') = ?
      OR JSONExtractString(sc.raw, 'experiment') = ''
    )
  GROUP BY sc.run_id, sc.span_id, sc.scope, sc.kind, sc.created_at, sc.raw
  HAVING JSONExtractString(sc.raw, 'experiment') = ?
    OR (
      JSONExtractString(sc.raw, 'experiment') = ''
      AND if(
        sc.scope = 'run',
        argMaxIf(e.name, (e.created_at, e.raw), e.created_at <= sc.created_at),
        coalesce(
          nullIf(argMaxIf(e.name, (e.created_at, e.raw), e.created_at <= sc.created_at), ''),
          argMin(e.name, (e.created_at, e.raw))
        )
      ) = ?
    )
),
latest_scores AS (
  SELECT run_id, span_id, kind, created_at, raw
  FROM attributed_emissions
  ORDER BY is_explicit DESC, created_at DESC, raw DESC
  LIMIT 1 BY run_id, span_id, kind
),
raw_scores AS (
  SELECT
    run_id,
    span_id,
    created_at,
    raw,
    substring(kind, 7) AS key,
    JSONExtractRaw(raw, 'value') AS val_raw,
    toUInt8(0) AS precedence
  FROM latest_scores
  WHERE startsWith(kind, 'score.')
  UNION ALL
  SELECT
    run_id,
    span_id,
    created_at,
    raw,
    kv.1 AS key,
    JSONExtractRaw(kv.2, 'value') AS val_raw,
    toUInt8(1) AS precedence
  FROM latest_scores
  ARRAY JOIN JSONExtractKeysAndValuesRaw(raw) AS kv
  WHERE kind = 'score' AND JSONType(raw) = 'Object'
),
scores AS (
  SELECT
    run_id,
    span_id,
    key,
    multiIf(
      val_raw = 'true', CAST(1.0, 'Nullable(Float64)'),
      val_raw = 'false', CAST(0.0, 'Nullable(Float64)'),
      JSONType(val_raw) IN ('Int64', 'UInt64', 'Double'), toFloat64OrNull(val_raw),
      CAST(NULL, 'Nullable(Float64)')
    ) AS val
  FROM raw_scores
  WHERE key != ''
  ORDER BY precedence ASC, created_at DESC, raw DESC
  LIMIT 1 BY run_id, span_id, key
),
attributed AS (
  SELECT
    run_id,
    span_id,
    key,
    assumeNotNull(val) AS value
  FROM scores
  WHERE val IS NOT NULL AND isFinite(val)
),
variant_scores AS (
  SELECT
    s.variant AS variant,
    a.key AS key,
    a.value AS value,
    count() OVER (PARTITION BY s.variant, a.key) AS n
  FROM spans AS s
  INNER JOIN attributed AS a USING (run_id, span_id)
),
metrics AS (
  SELECT
    variant,
    key,
    multiIf(
      isFinite(avg(value)), avg(value),
      isFinite(sum((value / 2.0) / n) * 2.0), greatest(min(value), least(max(value), sum((value / 2.0) / n) * 2.0)),
      sum((value / 2.0) / n) > 0, max(value),
      min(value)
    ) AS avg_val,
    min(value) AS min_val,
    max(value) AS max_val
  FROM variant_scores
  GROUP BY variant, key
),
variant_metrics AS (
  SELECT
    variant,
    arraySort(x -> x.1, groupArray((key, avg_val, min_val, max_val))) AS metrics
  FROM metrics
  GROUP BY variant
),
variants AS (
  SELECT
    variant,
    uniqExact(run_id) AS run_count,
    min(run_queued_at) AS first_seen,
    max(run_queued_at) AS last_seen,
    argMaxIf((selection_strategy, variant_weights), run_queued_at, is_selection AND selection_strategy != '') AS selection,
    maxIf(toNullable(run_queued_at), is_selection AND selection_strategy != '') AS strategy_at
  FROM spans
  GROUP BY variant
)
SELECT
  v.variant AS variant,
  v.run_count AS run_count,
  v.first_seen AS first_seen,
  v.last_seen AS last_seen,
  nullIf(v.selection.1, '') AS selection_strategy,
  nullIf(v.selection.2, '') AS variant_weights,
  v.strategy_at AS strategy_at,
  m.metrics AS metrics
FROM variants AS v
LEFT JOIN variant_metrics AS m USING (variant)
ORDER BY v.variant ASC`, runsSQL)

	return query, args, nil
}

// experimentCursor is the keyset ListExperiments pages by: (last_seen,
// function_id, name), all descending.
type experimentCursor struct {
	lastSeen   time.Time
	functionID uuid.UUID
	name       string
}

// A cursor's ID is "<function uuid>:<name>". The UUID's text is fixed
// width, so a name w/ colons still splits cleanly.
const experimentCursorField = "last_seen"

func encodeExperimentCursor(functionID uuid.UUID, name string, lastSeen time.Time) (string, error) {
	return encodeSessionCursor(functionID.String()+":"+name, experimentCursorField, lastSeen)
}

func decodeExperimentCursor(cursorStr string) (*experimentCursor, error) {
	cur, err := decodeSessionCursor(cursorStr, experimentCursorField)
	if err != nil || cur == nil {
		return nil, err
	}
	fnID, name, ok := strings.Cut(cur.id, ":")
	if !ok {
		return nil, invalidArgumentf("invalid cursor: not a cursor for this listing")
	}
	functionID, err := uuid.Parse(fnID)
	if err != nil {
		return nil, invalidArgumentf("invalid cursor: not a cursor for this listing")
	}
	return &experimentCursor{lastSeen: cur.at, functionID: functionID, name: name}, nil
}

// ResolveExperimentTimeRange defaults a zero until to now and a zero from to
// defaultExperimentWindow before until, like ResolveSessionTimeRange.
func ResolveExperimentTimeRange(from, until time.Time) (time.Time, time.Time, error) {
	if until.IsZero() {
		until = time.Now().UTC()
	}
	if from.IsZero() {
		from = until.Add(-defaultExperimentWindow)
	}
	if !from.Before(until) {
		return time.Time{}, time.Time{}, invalidArgumentf(
			"invalid time range: from (%s) must be before until (%s)",
			from.Format(time.RFC3339), until.Format(time.RFC3339),
		)
	}
	return from, until, nil
}

// Experiment is one experiment observed on one function.
type Experiment struct {
	Name              string
	Function          FunctionRef
	FunctionID        uuid.UUID
	SelectionStrategy string
	// Variants are the selection step's declared variants in order, then
	// any other variant runs were assigned to.
	Variants  []string
	TotalRuns int
	FirstSeen time.Time
	LastSeen  time.Time
	Cursor    string
}

// ExperimentsOpts are ListExperiments' caller-provided parameters.
// FunctionID, if set, scopes the listing to one function.
type ExperimentsOpts struct {
	FunctionID uuid.UUID
	From       time.Time
	Until      time.Time
	Cursor     string
	Limit      int
}

// ExperimentsResult is ListExperiments' output.
type ExperimentsResult struct {
	Experiments []Experiment
	HasMore     bool
}

// ListExperiments lists the experiments observed in (accountID, envID), one
// per (name, function), most recently seen first.
func ListExperiments(ctx context.Context, conn driver.Conn, accountID, envID uuid.UUID, opts ExperimentsOpts) (*ExperimentsResult, error) {
	from, until, err := ResolveExperimentTimeRange(opts.From, opts.Until)
	if err != nil {
		return nil, fmt.Errorf("dashboard: %w", err)
	}
	scope := Scope{
		AccountID: accountID, EnvID: envID,
		From: from, To: until,
		FunctionID: opts.FunctionID,
		Cursor:     opts.Cursor, Limit: opts.Limit,
	}
	result, err := Get(ctx, conn, scope, KeyExperiments)
	if err != nil {
		return nil, fmt.Errorf("dashboard: listing experiments: %w", err)
	}

	limit := resolveLimit(opts.Limit)
	idx := columnIndex(result.Columns)
	out := make([]Experiment, 0, len(result.Rows))
	for _, row := range result.Rows {
		exp, err := parseExperimentRow(row, idx)
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		out = append(out, exp)
	}

	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	return &ExperimentsResult{Experiments: out, HasMore: hasMore}, nil
}

func parseExperimentRow(row []any, idx map[string]int) (Experiment, error) {
	name, err := asString(col(row, idx, "name"), "name")
	if err != nil {
		return Experiment{}, err
	}
	functionID, err := asUUID(col(row, idx, "function_id"), "function_id")
	if err != nil {
		return Experiment{}, err
	}
	slug, err := asString(col(row, idx, "function_slug"), "function_slug")
	if err != nil {
		return Experiment{}, err
	}
	appID, err := asUUID(col(row, idx, "app_id"), "app_id")
	if err != nil {
		return Experiment{}, err
	}
	appName, err := asString(col(row, idx, "app_name"), "app_name")
	if err != nil {
		return Experiment{}, err
	}
	strategy, err := asNullableString(col(row, idx, "selection_strategy"))
	if err != nil {
		return Experiment{}, err
	}
	declared, err := asStrings(col(row, idx, "available_variants"), "available_variants")
	if err != nil {
		return Experiment{}, err
	}
	observed, err := asStrings(col(row, idx, "observed_variants"), "observed_variants")
	if err != nil {
		return Experiment{}, err
	}
	totalRuns, err := asInt64(col(row, idx, "total_runs"), "total_runs")
	if err != nil {
		return Experiment{}, err
	}
	firstSeen, err := asTime(col(row, idx, "first_seen"), "first_seen")
	if err != nil {
		return Experiment{}, err
	}
	lastSeen, err := asTime(col(row, idx, "last_seen"), "last_seen")
	if err != nil {
		return Experiment{}, err
	}
	cursor, err := encodeExperimentCursor(functionID, name, lastSeen)
	if err != nil {
		return Experiment{}, fmt.Errorf("encoding experiment cursor: %w", err)
	}

	return Experiment{
		Name:              name,
		Function:          FunctionRef{Slug: slug, AppID: appID, AppName: appName},
		FunctionID:        functionID,
		SelectionStrategy: strategy,
		Variants:          mergeVariants(declared, observed),
		TotalRuns:         int(totalRuns),
		FirstSeen:         firstSeen,
		LastSeen:          lastSeen,
		Cursor:            cursor,
	}, nil
}

// mergeVariants is declared in order, then each observed variant declared
// doesn't have (observed is sorted).
func mergeVariants(declared, observed []string) []string {
	out := make([]string, 0, len(declared)+len(observed))
	for _, v := range declared {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	for _, v := range observed {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// ExperimentMetric is one score key's aggregate over a variant's spans.
type ExperimentMetric struct {
	Key           string
	Avg, Min, Max float64
}

// ExperimentVariant is one variant's run count and metrics.
type ExperimentVariant struct {
	Name     string
	RunCount int
	Metrics  []ExperimentMetric
}

// ExperimentWeight is a variant's weight in a weighted selection.
type ExperimentWeight struct {
	Variant string
	Weight  float64
}

// ExperimentDetail is one experiment's per-variant aggregates. Variants is
// empty when the experiment wasn't seen on the function in the window.
type ExperimentDetail struct {
	Name              string
	SelectionStrategy string
	Variants          []ExperimentVariant
	Weights           []ExperimentWeight
	FirstSeen         time.Time
	LastSeen          time.Time
}

// ExperimentOpts are GetExperiment's caller-provided parameters.
type ExperimentOpts struct {
	FunctionID uuid.UUID
	Name       string
	From       time.Time
	Until      time.Time
}

// GetExperiment aggregates one experiment on one function per variant: run
// counts and each score key's avg/min/max.
func GetExperiment(ctx context.Context, conn driver.Conn, accountID, envID uuid.UUID, opts ExperimentOpts) (*ExperimentDetail, error) {
	if opts.FunctionID == uuid.Nil || opts.Name == "" {
		return nil, invalidArgumentf("function id and experiment name are required")
	}
	from, until, err := ResolveExperimentTimeRange(opts.From, opts.Until)
	if err != nil {
		return nil, fmt.Errorf("dashboard: %w", err)
	}
	scope := Scope{
		AccountID: accountID, EnvID: envID,
		From: from, To: until,
		FunctionID: opts.FunctionID, ExperimentName: opts.Name,
	}

	result, err := Get(ctx, conn, scope, KeyExperiment)
	if err != nil {
		return nil, fmt.Errorf("dashboard: fetching experiment: %w", err)
	}
	detail := &ExperimentDetail{Name: opts.Name}
	var strategyAt time.Time
	idx := columnIndex(result.Columns)
	for _, row := range result.Rows {
		variant := ExperimentVariant{}
		if variant.Name, err = asString(col(row, idx, "variant"), "variant"); err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		runCount, err := asInt64(col(row, idx, "run_count"), "run_count")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		variant.RunCount = int(runCount)
		if variant.Metrics, err = asMetrics(col(row, idx, "metrics")); err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		detail.Variants = append(detail.Variants, variant)

		firstSeen, err := asTime(col(row, idx, "first_seen"), "first_seen")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		lastSeen, err := asTime(col(row, idx, "last_seen"), "last_seen")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		if detail.FirstSeen.IsZero() || firstSeen.Before(detail.FirstSeen) {
			detail.FirstSeen = firstSeen
		}
		if lastSeen.After(detail.LastSeen) {
			detail.LastSeen = lastSeen
		}

		at, err := asNullableTime(col(row, idx, "strategy_at"))
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		if !at.IsZero() && at.After(strategyAt) {
			strategyAt = at
			if detail.SelectionStrategy, err = asNullableString(col(row, idx, "selection_strategy")); err != nil {
				return nil, fmt.Errorf("dashboard: %w", err)
			}
			if detail.Weights, err = asWeights(col(row, idx, "variant_weights")); err != nil {
				return nil, fmt.Errorf("dashboard: %w", err)
			}
		}
	}
	return detail, nil
}
