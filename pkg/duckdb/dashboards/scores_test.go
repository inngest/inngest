package dashboards_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/duckdb/dashboards"
	"github.com/stretchr/testify/require"
)

type testScoreMetadata struct {
	runID        string
	queuedAt     time.Time
	appID        uuid.UUID
	appName      string
	functionID   uuid.UUID
	functionSlug string
	spanID       string
	scope        string
	stepType     *string
	kind         string
	isUser       bool
	values       any
	createdAt    time.Time
}

func insertScoreMetadata(t *testing.T, db *sql.DB, accountID, envID uuid.UUID, m testScoreMetadata) {
	t.Helper()
	values, err := json.Marshal(m.values)
	require.NoError(t, err)
	if m.scope == "" {
		m.scope = "step"
	}
	if m.appName == "" {
		m.appName = "app"
	}
	if m.functionSlug == "" {
		m.functionSlug = "app-fn"
	}
	if m.createdAt.IsZero() {
		m.createdAt = m.queuedAt.Add(time.Second)
	}
	_, err = db.ExecContext(t.Context(), `
INSERT INTO inngest.run_metadata
  (account_id, env_id, run_id, run_queued_at, app_id, app_name, function_id, function_slug, span_id, scope, step_type, kind, is_user, "values", created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);`,
		accountID.String(), envID.String(), m.runID, m.queuedAt,
		m.appID.String(), m.appName, m.functionID.String(), m.functionSlug,
		m.spanID, m.scope, m.stepType, m.kind, m.isUser, string(values), m.createdAt,
	)
	require.NoError(t, err)
}

type scoreFixture struct {
	db               *sql.DB
	accountID, envID uuid.UUID
	appID            uuid.UUID
	fnA, fnB         uuid.UUID
	base             time.Time
}

func newScoreFixture(t *testing.T) scoreFixture {
	t.Helper()
	db, cleanup := newTestDuckDB(t)
	t.Cleanup(cleanup)
	return scoreFixture{
		db:        db,
		accountID: uuid.New(),
		envID:     uuid.New(),
		appID:     uuid.New(),
		fnA:       uuid.New(),
		fnB:       uuid.New(),
		base:      time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
	}
}

func (f scoreFixture) md(t *testing.T, m testScoreMetadata) {
	t.Helper()
	if m.appID == uuid.Nil {
		m.appID = f.appID
	}
	if m.functionID == uuid.Nil {
		m.functionID = f.fnA
	}
	insertScoreMetadata(t, f.db, f.accountID, f.envID, m)
}

func TestResolveScoreBucketSeconds(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		requested uint32
		window    time.Duration
		want      uint32
	}{
		{"empty window -> 1m", 0, 0, 60},
		{"5m -> 1m", 0, 5 * time.Minute, 60},
		{"1h -> 1m", 0, time.Hour, 60},
		{">= 3h -> 5m", 0, 4 * time.Hour, 5 * 60},
		{">= 6h -> 10m", 0, 7 * time.Hour, 10 * 60},
		{">= 12h -> 15m", 0, 12 * time.Hour, 15 * 60},
		{">= 1d -> 30m", 0, 24 * time.Hour, 30 * 60},
		{">= 3d -> 1h", 0, 4 * 24 * time.Hour, 60 * 60},
		{">= 7d -> 3h", 0, 8 * 24 * time.Hour, 3 * 60 * 60},
		{">= 14d -> 6h", 0, 15 * 24 * time.Hour, 6 * 60 * 60},
		{">= 30d -> 12h", 0, 31 * 24 * time.Hour, 12 * 60 * 60},
		{"explicit 30 passes through", 30, time.Hour, 30},
		{"explicit too large clamps down", 1_000_000, time.Hour, 86_400},
		{"explicit at upper bound", 86_400, 365 * 24 * time.Hour, 86_400},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dashboards.ResolveScoreBucketSeconds(tc.requested, base, base.Add(tc.window))
			require.Equal(t, tc.want, got)
		})
	}
}

func TestListScoreNames(t *testing.T) {
	f := newScoreFixture(t)
	from := f.base
	until := f.base.Add(time.Hour)

	// Per-name numeric score (step scope) + older emission that should be shadowed.
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(5 * time.Minute), spanID: "s1",
		kind: "score.accuracy", values: map[string]any{"value": 0.9},
		createdAt: from.Add(6 * time.Minute),
	})
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(5 * time.Minute), spanID: "s1",
		kind: "score.accuracy", values: map[string]any{"value": true},
		createdAt: from.Add(5*time.Minute + time.Second),
	})

	// Per-name boolean score across step, step_attempt, and run scopes.
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(10 * time.Minute), spanID: "s2",
		scope: "step", kind: "score.pii_detected", values: map[string]any{"value": true},
	})
	f.md(t, testScoreMetadata{
		runID: "r2", queuedAt: from.Add(15 * time.Minute), spanID: "s3",
		scope: "step_attempt", kind: "score.pii_detected", values: map[string]any{"value": false},
	})
	f.md(t, testScoreMetadata{
		runID: "r2", queuedAt: from.Add(15 * time.Minute), spanID: "r2-root",
		scope: "run", kind: "score.pii_detected", values: map[string]any{"value": true},
	})

	// Numeric 0/1 stays NUMERIC (not BOOLEAN).
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(20 * time.Minute), spanID: "s4",
		kind: "score.binary_num", values: map[string]any{"value": 1},
	})
	f.md(t, testScoreMetadata{
		runID: "r2", queuedAt: from.Add(20 * time.Minute), spanID: "s5",
		kind: "score.binary_num", values: map[string]any{"value": 0},
	})

	// Mixed bool + numeric classifies as NUMERIC.
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(25 * time.Minute), spanID: "s6",
		kind: "score.mixed", values: map[string]any{"value": true},
	})
	f.md(t, testScoreMetadata{
		runID: "r2", queuedAt: from.Add(25 * time.Minute), spanID: "s7",
		kind: "score.mixed", values: map[string]any{"value": 0.5},
	})

	// Legacy score map: per-name wins on same span; legacy-only key is read.
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(30 * time.Minute), spanID: "s8",
		kind: "score.dotted.name", values: map[string]any{"value": true},
	})
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(30 * time.Minute), spanID: "s8",
		kind: "score", values: map[string]any{
			"dotted.name": map[string]any{"value": 42},
			"legacy_only": map[string]any{"value": 0.75},
		},
	})

	// Different function (fnB).
	f.md(t, testScoreMetadata{
		runID: "r3", queuedAt: from.Add(35 * time.Minute), functionID: f.fnB, spanID: "s9",
		kind: "score.fn_b_only", values: map[string]any{"value": 1.5},
	})

	// Rows that must be excluded:
	// 1. groupExperiment step
	f.md(t, testScoreMetadata{
		runID: "r4", queuedAt: from.Add(10 * time.Minute), spanID: "s-exp",
		scope: "step", stepType: new("groupExperiment"),
		kind: "score.ignored_exp_step", values: map[string]any{"value": 1},
	})
	// 2. extended_trace / request scopes
	f.md(t, testScoreMetadata{
		runID: "r4", queuedAt: from.Add(10 * time.Minute), spanID: "s-ext",
		scope: "extended_trace", kind: "score.ignored_ext", values: map[string]any{"value": 1},
	})
	// 3. userland metadata
	f.md(t, testScoreMetadata{
		runID: "r4", queuedAt: from.Add(10 * time.Minute), spanID: "s-user",
		isUser: true, kind: "score.ignored_user", values: map[string]any{"value": 1},
	})
	// 4. non-numeric / string value
	f.md(t, testScoreMetadata{
		runID: "r4", queuedAt: from.Add(10 * time.Minute), spanID: "s-str",
		kind: "score.ignored_str", values: map[string]any{"value": "not-a-number"},
	})
	// 5. outside [from, until) (at exact until)
	f.md(t, testScoreMetadata{
		runID: "r4", queuedAt: until, spanID: "s-edge",
		kind: "score.ignored_edge", values: map[string]any{"value": 1},
	})
	// 6. different tenant
	insertScoreMetadata(t, f.db, uuid.New(), f.envID, testScoreMetadata{
		runID: "r5", queuedAt: from.Add(10 * time.Minute), appID: f.appID, functionID: f.fnA, spanID: "s-other",
		kind: "score.ignored_tenant", values: map[string]any{"value": 1},
	})

	got, err := dashboards.ListScoreNames(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreNamesOpts{
		From:  from,
		Until: until,
	})
	require.NoError(t, err)
	require.Equal(t, []dashboards.Score{
		{Name: "accuracy", Kind: dashboards.ScoreKindNumeric},
		{Name: "binary_num", Kind: dashboards.ScoreKindNumeric},
		{Name: "dotted.name", Kind: dashboards.ScoreKindBoolean},
		{Name: "fn_b_only", Kind: dashboards.ScoreKindNumeric},
		{Name: "legacy_only", Kind: dashboards.ScoreKindNumeric},
		{Name: "mixed", Kind: dashboards.ScoreKindNumeric},
		{Name: "pii_detected", Kind: dashboards.ScoreKindBoolean},
	}, got)

	// Scoped to fnB only.
	gotFnB, err := dashboards.ListScoreNames(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreNamesOpts{
		FunctionIDs: []uuid.UUID{f.fnB},
		From:        from,
		Until:       until,
	})
	require.NoError(t, err)
	require.Equal(t, []dashboards.Score{
		{Name: "fn_b_only", Kind: dashboards.ScoreKindNumeric},
	}, gotFnB)
}

func TestGetScoreTimeSeries(t *testing.T) {
	f := newScoreFixture(t)
	from := f.base                  // 12:00:00
	until := f.base.Add(30 * time.Minute) // 12:30:00 -> 3 buckets of 600s (10m)

	// Bucket 0 [12:00, 12:10): quality = [10, 20, 30] across 2 runs (r1 has step+run, r2 has step)
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(1 * time.Minute), spanID: "s1", scope: "step",
		kind: "score.quality", values: map[string]any{"value": 10},
	})
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(1 * time.Minute), spanID: "r1-root", scope: "run",
		kind: "score.quality", values: map[string]any{"value": 20},
	})
	f.md(t, testScoreMetadata{
		runID: "r2", queuedAt: from.Add(5 * time.Minute), spanID: "s2", scope: "step",
		kind: "score.quality", values: map[string]any{"value": 30},
	})

	// Bucket 0 [12:00, 12:10): ok (boolean) = [true, false, true] across 2 runs
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(1 * time.Minute), spanID: "s1", scope: "step",
		kind: "score.ok", values: map[string]any{"value": true},
	})
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(1 * time.Minute), spanID: "r1-root", scope: "run",
		kind: "score.ok", values: map[string]any{"value": false},
	})
	f.md(t, testScoreMetadata{
		runID: "r2", queuedAt: from.Add(5 * time.Minute), spanID: "s2", scope: "step",
		kind: "score.ok", values: map[string]any{"value": true},
	})

	// Bucket 1 [12:10, 12:20): empty! (tests dense zero-count buckets)

	// Bucket 2 [12:20, 12:30): quality = [100] on r3
	f.md(t, testScoreMetadata{
		runID: "r3", queuedAt: from.Add(22 * time.Minute), spanID: "s3", scope: "step",
		kind: "score.quality", values: map[string]any{"value": 100},
	})

	series, err := dashboards.GetScoreTimeSeries(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreTimeSeriesOpts{
		From:          from,
		Until:         until,
		BucketSeconds: 600,
	})
	require.NoError(t, err)
	require.Len(t, series, 2)

	// Series 0: ok (BOOLEAN)
	okSeries := series[0]
	require.Equal(t, "ok", okSeries.ScoreName)
	require.Equal(t, dashboards.ScoreKindBoolean, okSeries.Kind)
	require.Equal(t, uint32(600), okSeries.BucketSeconds)
	require.Len(t, okSeries.Buckets, 3)

	require.Equal(t, from, okSeries.Buckets[0].BucketStart)
	require.Equal(t, uint64(2), okSeries.Buckets[0].RunCount)
	require.NotNil(t, okSeries.Buckets[0].TrueCount)
	require.Equal(t, uint64(2), *okSeries.Buckets[0].TrueCount)
	require.NotNil(t, okSeries.Buckets[0].FalseCount)
	require.Equal(t, uint64(1), *okSeries.Buckets[0].FalseCount)

	// Quiet buckets have 0 runs and nil stats.
	for _, idx := range []int{1, 2} {
		require.Equal(t, from.Add(time.Duration(idx*10)*time.Minute), okSeries.Buckets[idx].BucketStart)
		require.Equal(t, uint64(0), okSeries.Buckets[idx].RunCount)
		require.Nil(t, okSeries.Buckets[idx].Avg)
		require.Nil(t, okSeries.Buckets[idx].TrueCount)
		require.Nil(t, okSeries.Buckets[idx].FalseCount)
	}

	// Series 1: quality (NUMERIC)
	qSeries := series[1]
	require.Equal(t, "quality", qSeries.ScoreName)
	require.Equal(t, dashboards.ScoreKindNumeric, qSeries.Kind)
	require.Len(t, qSeries.Buckets, 3)

	b0 := qSeries.Buckets[0]
	require.Equal(t, uint64(2), b0.RunCount)
	require.NotNil(t, b0.Avg)
	require.InDelta(t, 20.0, *b0.Avg, 1e-9)
	require.NotNil(t, b0.Max)
	require.InDelta(t, 30.0, *b0.Max, 1e-9)
	require.NotNil(t, b0.P50)
	require.InDelta(t, 20.0, *b0.P50, 1e-9)
	require.NotNil(t, b0.P90)
	require.InDelta(t, 28.0, *b0.P90, 1e-9)
	require.NotNil(t, b0.P99)
	require.InDelta(t, 29.8, *b0.P99, 1e-9)
	// TrueCount/FalseCount must stay nil for NUMERIC series.
	require.Nil(t, b0.TrueCount)
	require.Nil(t, b0.FalseCount)

	// Bucket 1 is empty.
	require.Equal(t, uint64(0), qSeries.Buckets[1].RunCount)
	require.Nil(t, qSeries.Buckets[1].Avg)

	// Bucket 2 has 100.
	require.Equal(t, uint64(1), qSeries.Buckets[2].RunCount)
	require.InDelta(t, 100.0, *qSeries.Buckets[2].Avg, 1e-9)
}

func TestGetScoreTimeSeries_FilterAndValidation(t *testing.T) {
	f := newScoreFixture(t)
	from := f.base
	until := f.base.Add(10 * time.Minute)

	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(time.Minute), spanID: "s1",
		kind: "score.a", values: map[string]any{"value": 1.0},
	})
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(time.Minute), spanID: "s1",
		kind: "score.b", values: map[string]any{"value": 2.0},
	})
	// Score name w/ quotes & backslash.
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(time.Minute), spanID: "s1",
		kind: `score.c'\"d`, values: map[string]any{"value": 3.0},
	})

	// Partial filter preserves discovered order and deduplicates.
	got, err := dashboards.GetScoreTimeSeries(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreTimeSeriesOpts{
		From:          from,
		Until:         until,
		ScoreNames:    []string{`c'\"d`, "a", "a", "unknown"},
		BucketSeconds: 600,
	})
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "a", got[0].ScoreName)
	require.Equal(t, `c'\"d`, got[1].ScoreName)

	// Total miss returns empty slice, no error.
	miss, err := dashboards.GetScoreTimeSeries(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreTimeSeriesOpts{
		From:          from,
		Until:         until,
		ScoreNames:    []string{"nope"},
		BucketSeconds: 600,
	})
	require.NoError(t, err)
	require.NotNil(t, miss)
	require.Empty(t, miss)

	// Too many buckets rejected as InvalidArgumentError.
	_, err = dashboards.GetScoreTimeSeries(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreTimeSeriesOpts{
		From:          from,
		Until:         from.Add(2000 * time.Second),
		BucketSeconds: 1,
	})
	var badArg *dashboards.InvalidArgumentError
	require.ErrorAs(t, err, &badArg)

	// Too many scoreNames rejected as InvalidArgumentError.
	many := make([]string, 201)
	for i := range many {
		many[i] = "s"
	}
	_, err = dashboards.GetScoreTimeSeries(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreTimeSeriesOpts{
		From:       from,
		Until:      until,
		ScoreNames: many,
	})
	require.True(t, errors.As(err, &badArg))
}

func TestGetScoreTimeSeries_LargeFiniteValues(t *testing.T) {
	f := newScoreFixture(t)
	from := f.base
	until := f.base.Add(10 * time.Minute)
	huge := math.MaxFloat64 / 2

	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(time.Minute), spanID: "s1",
		kind: "score.huge", values: map[string]any{"value": huge},
	})
	f.md(t, testScoreMetadata{
		runID: "r2", queuedAt: from.Add(2 * time.Minute), spanID: "s2",
		kind: "score.huge", values: map[string]any{"value": huge},
	})
	f.md(t, testScoreMetadata{
		runID: "r3", queuedAt: from.Add(3 * time.Minute), spanID: "s3",
		kind: "score.huge", values: map[string]any{"value": huge},
	})

	series, err := dashboards.GetScoreTimeSeries(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreTimeSeriesOpts{
		From:          from,
		Until:         until,
		BucketSeconds: 600,
	})
	require.NoError(t, err)
	require.Len(t, series, 1)
	require.NotNil(t, series[0].Buckets[0].Avg)
	require.False(t, math.IsInf(*series[0].Buckets[0].Avg, 0))
	require.InDelta(t, huge, *series[0].Buckets[0].Avg, huge*1e-12)
}

func TestGetScoreTimeSeries_ExplicitNamePastDiscoveryLimit(t *testing.T) {
	f := newScoreFixture(t)
	from := f.base
	until := f.base.Add(10 * time.Minute)

	// Seed 501 distinct scores in one legacy score map so score_500 falls past
	// the 500-key discovery limit alphabetically.
	vals := make(map[string]any, 501)
	for i := range 501 {
		vals[fmt.Sprintf("score_%03d", i)] = map[string]any{"value": float64(i)}
	}
	f.md(t, testScoreMetadata{
		runID: "r1", queuedAt: from.Add(time.Minute), spanID: "s1",
		kind: "score", values: vals,
	})

	all, err := dashboards.ListScoreNames(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreNamesOpts{
		From:  from,
		Until: until,
	})
	require.NoError(t, err)
	require.Len(t, all, 500)

	// Explicitly requesting score_500 must still return its series.
	got, err := dashboards.GetScoreTimeSeries(t.Context(), f.db, f.accountID, f.envID, dashboards.ScoreTimeSeriesOpts{
		From:          from,
		Until:         until,
		ScoreNames:    []string{"score_500"},
		BucketSeconds: 600,
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "score_500", got[0].ScoreName)
	require.Equal(t, dashboards.ScoreKindNumeric, got[0].Kind)
	require.NotNil(t, got[0].Buckets[0].Avg)
	require.InDelta(t, 500.0, *got[0].Buckets[0].Avg, 1e-9)
}
