// scores.go holds the Scores domain's registry entries, the ClickHouse OSS
// counterpart of Cloud's pkg/applogic/scores. It reads score metadata Inngest
// records in `run_metadata` (both per-name `score.<name>` and legacy `score`
// map kinds, w/ per-name taking precedence on the same span) across step and
// run scopes (excluding groupExperiment steps), using parameterized ClickHouse
// SQL so score names never reach the SQL text.
package dashboards

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
)

const (
	KeyScoreNames      = "score_names"
	KeyScoreTimeSeries = "score_time_series"
)

const (
	scoreBucketSecondsMin    = 1
	scoreBucketSecondsMax    = 86_400
	maxScoreBucketsPerSeries = 1000
	maxScoreNames            = 200
	maxDiscoveredScoreKeys   = 500
)

// ScoreKind classifies a score's value space: BOOLEAN iff every observation in
// the window is JSON boolean-typed, otherwise NUMERIC.
type ScoreKind string

const (
	ScoreKindNumeric ScoreKind = "NUMERIC"
	ScoreKindBoolean ScoreKind = "BOOLEAN"
)

// Normalize returns k if it is a known kind, otherwise ScoreKindNumeric.
func (k ScoreKind) Normalize() ScoreKind {
	switch k {
	case ScoreKindNumeric, ScoreKindBoolean:
		return k
	default:
		return ScoreKindNumeric
	}
}

// Score is one distinct score name observed in the window plus its kind.
type Score struct {
	Name string
	Kind ScoreKind
}

// ScoreSeries is one named score, bucketed into time-ordered windows.
type ScoreSeries struct {
	ScoreName     string
	Kind          ScoreKind
	BucketSeconds uint32
	Buckets       []ScoreBucket
}

// ScoreBucket is a single time-window aggregate for a score. Stats are
// pointers so empty buckets serialize as null rather than 0; TrueCount and
// FalseCount are populated only for BOOLEAN-kind series.
type ScoreBucket struct {
	BucketStart time.Time
	RunCount    uint64
	Avg         *float64
	Max         *float64
	P50         *float64
	P90         *float64
	P99         *float64
	TrueCount   *uint64
	FalseCount  *uint64
}

// ScoreNamesOpts are ListScoreNames' caller-provided parameters.
// ScoreNames, if non-empty, filters to those names before the discovery limit.
type ScoreNamesOpts struct {
	FunctionIDs []uuid.UUID
	ScoreNames  []string
	From        time.Time
	Until       time.Time
}

// ScoreTimeSeriesOpts are GetScoreTimeSeries' caller-provided parameters.
// Empty ScoreNames returns every score in the window; BucketSeconds 0
// auto-picks from the window via ResolveScoreBucketSeconds.
type ScoreTimeSeriesOpts struct {
	FunctionIDs   []uuid.UUID
	From          time.Time
	Until         time.Time
	ScoreNames    []string
	BucketSeconds uint32
}

// scoreBaseCTE returns the shared CTE prefix that reads `run_metadata` for a
// tenant/window, excludes userland and groupExperiment steps, collapses each
// (run_id, span_id, kind) to its latest emission, unfolds both score shapes
// (per-name `score.<name>` taking precedence over legacy `score`), and
// classifies each value as boolean or finite Float64.
func scoreBaseCTE(functionIDs []uuid.UUID) (string, []any) {
	var fnFilter string
	var extraArgs []any
	if len(functionIDs) > 0 {
		placeholders := make([]string, len(functionIDs))
		extraArgs = make([]any, len(functionIDs))
		for i, id := range functionIDs {
			placeholders[i] = "?"
			extraArgs[i] = id.String()
		}
		fnFilter = "\n    AND function_id IN (" + strings.Join(placeholders, ", ") + ")"
	}

	cte := fmt.Sprintf(`WITH latest_scores AS (
  SELECT run_id, run_queued_at, span_id, kind, values AS raw
  FROM run_metadata
  WHERE account_id = ?
    AND env_id = ?
    AND run_queued_at >= fromUnixTimestamp64Milli(?)
    AND run_queued_at < fromUnixTimestamp64Milli(?)
    AND NOT is_user
    AND (kind = 'score' OR startsWith(kind, 'score.'))
    AND ((scope IN ('step', 'step_attempt') AND coalesce(step_type, '') != 'groupExperiment') OR scope = 'run')%s
  ORDER BY created_at DESC, values DESC
  LIMIT 1 BY run_id, span_id, kind
),
raw_scores AS (
  SELECT
    run_id,
    run_queued_at,
    span_id,
    substring(kind, 7) AS key,
    JSONExtractRaw(raw, 'value') AS val_raw,
    toUInt8(0) AS precedence
  FROM latest_scores
  WHERE startsWith(kind, 'score.')
  UNION ALL
  SELECT
    run_id,
    run_queued_at,
    span_id,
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
    run_queued_at,
    key,
    val_raw IN ('true', 'false') AS is_bool,
    multiIf(
      val_raw = 'true', CAST(1.0, 'Nullable(Float64)'),
      val_raw = 'false', CAST(0.0, 'Nullable(Float64)'),
      JSONType(val_raw) IN ('Int64', 'UInt64', 'Double'), toFloat64OrNull(val_raw),
      CAST(NULL, 'Nullable(Float64)')
    ) AS value
  FROM raw_scores
  WHERE key != ''
  ORDER BY precedence ASC
  LIMIT 1 BY run_id, span_id, key
)`, fnFilter)

	return cte, extraArgs
}

func buildScoreNamesSQL(scope Scope) (string, []any, error) {
	cte, fnArgs := scoreBaseCTE(scope.FunctionIDs)
	args := []any{
		scope.AccountID.String(),
		scope.EnvID.String(),
		scope.From.UnixMilli(),
		scope.To.UnixMilli(),
	}
	args = append(args, fnArgs...)

	var nameFilter string
	if len(scope.ScoreNames) > 0 {
		placeholders := make([]string, len(scope.ScoreNames))
		for i, name := range scope.ScoreNames {
			placeholders[i] = "?"
			args = append(args, name)
		}
		nameFilter = "\n  AND key IN (" + strings.Join(placeholders, ", ") + ")"
	}
	args = append(args, maxDiscoveredScoreKeys)

	query := cte + fmt.Sprintf(`
SELECT
  key,
  count() AS seen,
  countIf(is_bool) AS bool_count
FROM scores
WHERE value IS NOT NULL AND isFinite(value)%s
GROUP BY key
ORDER BY key ASC
LIMIT ?`, nameFilter)
	return query, args, nil
}

func buildScoreTimeSeriesSQL(scope Scope) (string, []any, error) {
	if scope.BucketSeconds == 0 {
		return "", nil, invalidArgumentf("bucket seconds must be > 0")
	}

	cte, fnArgs := scoreBaseCTE(scope.FunctionIDs)
	args := []any{
		scope.AccountID.String(),
		scope.EnvID.String(),
		scope.From.UnixMilli(),
		scope.To.UnixMilli(),
	}
	args = append(args, fnArgs...)

	bucket := int64(scope.BucketSeconds)
	args = append(args, bucket, bucket)

	var nameFilter string
	if len(scope.ScoreNames) > 0 {
		placeholders := make([]string, len(scope.ScoreNames))
		for i, name := range scope.ScoreNames {
			placeholders[i] = "?"
			args = append(args, name)
		}
		nameFilter = "\n    AND key IN (" + strings.Join(placeholders, ", ") + ")"
	}

	query := cte + fmt.Sprintf(`,
valid_scores AS (
  SELECT
    toDateTime(intDiv(toInt64(toUnixTimestamp(run_queued_at)), ?) * ?, 'UTC') AS bucket_start,
    run_id,
    key,
    assumeNotNull(scores.value) AS val
  FROM scores
  WHERE scores.value IS NOT NULL AND isFinite(scores.value)%s
),
counted AS (
  SELECT
    bucket_start,
    run_id,
    key,
    val AS value,
    count() OVER (PARTITION BY bucket_start, key) AS n
  FROM valid_scores
)
SELECT
  bucket_start,
  key,
  uniqExact(run_id) AS run_count,
  multiIf(
    isFinite(avg(value)), avg(value),
    isFinite(sum((value / 2.0) / n) * 2.0), greatest(min(value), least(max(value), sum((value / 2.0) / n) * 2.0)),
    sum((value / 2.0) / n) > 0, max(value),
    min(value)
  ) AS avg_value,
  max(value) AS max_value,
  quantileExactInclusive(0.50)(value) AS p50,
  quantileExactInclusive(0.90)(value) AS p90,
  quantileExactInclusive(0.99)(value) AS p99,
  countIf(value = 1) AS true_count,
  countIf(value = 0) AS false_count
FROM counted
GROUP BY bucket_start, key
ORDER BY bucket_start ASC, key ASC`, nameFilter)

	return query, args, nil
}

// ResolveScoreBucketSeconds picks a bucket width from the window when
// requested is 0, and clamps explicit values to [1, 86400]. The auto-pick
// mirrors Cloud's metrics.Granularity ladder so score and metric x-axes stay
// aligned.
func ResolveScoreBucketSeconds(requested uint32, from, to time.Time) uint32 {
	if requested != 0 {
		return clampScoreBucket(requested)
	}
	dur := to.Sub(from)
	const day = 24 * time.Hour
	var g time.Duration
	switch {
	case dur >= 30*day:
		g = 12 * time.Hour
	case dur >= 14*day:
		g = 6 * time.Hour
	case dur >= 7*day:
		g = 3 * time.Hour
	case dur >= 3*day:
		g = time.Hour
	case dur >= day:
		g = 30 * time.Minute
	case dur >= 12*time.Hour:
		g = 15 * time.Minute
	case dur >= 6*time.Hour:
		g = 10 * time.Minute
	case dur >= 3*time.Hour:
		g = 5 * time.Minute
	default:
		g = time.Minute
	}
	return clampScoreBucket(uint32(g.Seconds()))
}

func clampScoreBucket(s uint32) uint32 {
	if s < scoreBucketSecondsMin {
		return scoreBucketSecondsMin
	}
	if s > scoreBucketSecondsMax {
		return scoreBucketSecondsMax
	}
	return s
}

func resolveScoreTimeRange(from, until time.Time) (time.Time, time.Time, error) {
	if until.IsZero() {
		until = time.Now().UTC()
	}
	if from.IsZero() {
		return time.Time{}, time.Time{}, invalidArgumentf("from is required")
	}
	from, until = from.UTC(), until.UTC()
	if !from.Before(until) {
		return time.Time{}, time.Time{}, invalidArgumentf(
			"invalid time range: from (%s) must be before until (%s)",
			from.Format(time.RFC3339), until.Format(time.RFC3339),
		)
	}
	return from, until, nil
}

func scoreKindFromCounts(seen, boolish uint64) ScoreKind {
	if seen > 0 && boolish == seen {
		return ScoreKindBoolean
	}
	return ScoreKindNumeric
}

// ListScoreNames returns the distinct score names observed in (accountID,
// envID) during [From, Until), along with each score's kind (NUMERIC vs
// BOOLEAN).
func ListScoreNames(ctx context.Context, conn driver.Conn, accountID, envID uuid.UUID, opts ScoreNamesOpts) ([]Score, error) {
	from, until, err := resolveScoreTimeRange(opts.From, opts.Until)
	if err != nil {
		return nil, fmt.Errorf("dashboard: %w", err)
	}
	scope := Scope{
		AccountID:   accountID,
		EnvID:       envID,
		From:        from,
		To:          until,
		FunctionIDs: opts.FunctionIDs,
		ScoreNames:  opts.ScoreNames,
	}
	result, err := Get(ctx, conn, scope, KeyScoreNames)
	if err != nil {
		return nil, fmt.Errorf("dashboard: listing score names: %w", err)
	}

	idx := columnIndex(result.Columns)
	out := make([]Score, 0, len(result.Rows))
	for _, row := range result.Rows {
		name, err := asString(col(row, idx, "key"), "key")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		seen, err := asUint64(col(row, idx, "seen"), "seen")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		boolCount, err := asUint64(col(row, idx, "bool_count"), "bool_count")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		out = append(out, Score{
			Name: name,
			Kind: scoreKindFromCounts(seen, boolCount),
		})
	}
	return out, nil
}

// GetScoreTimeSeries returns one dense, epoch-aligned ScoreSeries per matched
// score over [floor(From), Until). Empty opts.ScoreNames returns every score
// in the window.
func GetScoreTimeSeries(ctx context.Context, conn driver.Conn, accountID, envID uuid.UUID, opts ScoreTimeSeriesOpts) ([]ScoreSeries, error) {
	from, until, err := resolveScoreTimeRange(opts.From, opts.Until)
	if err != nil {
		return nil, fmt.Errorf("dashboard: %w", err)
	}
	if len(opts.ScoreNames) > maxScoreNames {
		return nil, fmt.Errorf("dashboard: %w", invalidArgumentf("too many scoreNames: got %d, max %d", len(opts.ScoreNames), maxScoreNames))
	}

	bucket := ResolveScoreBucketSeconds(opts.BucketSeconds, from, until)
	step := time.Duration(bucket) * time.Second
	gridStart := time.Unix(from.Unix()/int64(bucket)*int64(bucket), 0).UTC()
	if until.Sub(gridStart) > time.Duration(maxScoreBucketsPerSeries)*step {
		return nil, fmt.Errorf("dashboard: %w", invalidArgumentf(
			"time range would produce more than %d buckets per score; widen bucketSeconds or shrink the time range",
			maxScoreBucketsPerSeries,
		))
	}

	starts := make([]time.Time, 0, until.Sub(gridStart)/step+1)
	for t := gridStart; t.Before(until); t = t.Add(step) {
		starts = append(starts, t)
	}

	selected, err := ListScoreNames(ctx, conn, accountID, envID, ScoreNamesOpts{
		FunctionIDs: opts.FunctionIDs,
		ScoreNames:  opts.ScoreNames,
		From:        from,
		Until:       until,
	})
	if err != nil {
		return nil, err
	}
	if len(selected) == 0 {
		return []ScoreSeries{}, nil
	}
	if len(selected) > maxScoreNames {
		selected = selected[:maxScoreNames]
	}

	selectedNames := make([]string, len(selected))
	seriesIdx := make(map[string]int, len(selected))
	bucketsBySeries := make([]map[int64]ScoreBucket, len(selected))
	for i, s := range selected {
		selectedNames[i] = s.Name
		seriesIdx[s.Name] = i
		bucketsBySeries[i] = make(map[int64]ScoreBucket)
	}

	scope := Scope{
		AccountID:     accountID,
		EnvID:         envID,
		From:          from,
		To:            until,
		FunctionIDs:   opts.FunctionIDs,
		ScoreNames:    selectedNames,
		BucketSeconds: bucket,
	}
	result, err := Get(ctx, conn, scope, KeyScoreTimeSeries)
	if err != nil {
		return nil, fmt.Errorf("dashboard: fetching score time series: %w", err)
	}

	idx := columnIndex(result.Columns)
	for _, row := range result.Rows {
		name, err := asString(col(row, idx, "key"), "key")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		si, ok := seriesIdx[name]
		if !ok {
			continue
		}
		bucketStart, err := asTime(col(row, idx, "bucket_start"), "bucket_start")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		runCount, err := asUint64(col(row, idx, "run_count"), "run_count")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		avgVal, err := asNullableFloat64(col(row, idx, "avg_value"), "avg_value")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		maxVal, err := asNullableFloat64(col(row, idx, "max_value"), "max_value")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		p50, err := asNullableFloat64(col(row, idx, "p50"), "p50")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		p90, err := asNullableFloat64(col(row, idx, "p90"), "p90")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}
		p99, err := asNullableFloat64(col(row, idx, "p99"), "p99")
		if err != nil {
			return nil, fmt.Errorf("dashboard: %w", err)
		}

		b := ScoreBucket{
			BucketStart: bucketStart.UTC(),
			RunCount:    runCount,
			Avg:         avgVal,
			Max:         maxVal,
			P50:         p50,
			P90:         p90,
			P99:         p99,
		}
		if selected[si].Kind == ScoreKindBoolean {
			tc, err := asUint64(col(row, idx, "true_count"), "true_count")
			if err != nil {
				return nil, fmt.Errorf("dashboard: %w", err)
			}
			fc, err := asUint64(col(row, idx, "false_count"), "false_count")
			if err != nil {
				return nil, fmt.Errorf("dashboard: %w", err)
			}
			b.TrueCount = &tc
			b.FalseCount = &fc
		}
		bucketsBySeries[si][bucketStart.UTC().Unix()] = b
	}

	out := make([]ScoreSeries, len(selected))
	for i, s := range selected {
		buckets := make([]ScoreBucket, 0, len(starts))
		for _, t := range starts {
			if b, ok := bucketsBySeries[i][t.Unix()]; ok {
				b.BucketStart = t
				buckets = append(buckets, b)
			} else {
				buckets = append(buckets, ScoreBucket{BucketStart: t})
			}
		}
		out[i] = ScoreSeries{
			ScoreName:     s.Name,
			Kind:          s.Kind,
			BucketSeconds: bucket,
			Buckets:       buckets,
		}
	}
	return out, nil
}
