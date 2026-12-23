package dashboards_test

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/clickhouse/dashboards"
	chdriver "github.com/inngest/inngest/pkg/clickhouse/driver"
	chdb "github.com/inngest/inngest/pkg/db/clickhouse"
	"github.com/stretchr/testify/require"
)

var sharedCH *chdriver.Handle

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	h, err := chdriver.Open(ctx, chdriver.Options{
		Mode:     chdriver.ModeSubprocess,
		Database: "dashboards_test",
		Persist:  false,
	})
	if err == nil {
		err = chdb.Migrate(ctx, h, chdb.MigrateOptions{})
	}
	cancel()
	if err != nil {
		if h != nil {
			_ = h.Close(context.Background())
		}
		os.Stderr.WriteString("dashboards_test: failed to start managed ClickHouse: " + err.Error() + "\n")
		os.Exit(1)
	}
	sharedCH = h

	code := m.Run()

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 15*time.Second)
	_ = sharedCH.Close(closeCtx)
	closeCancel()
	os.Exit(code)
}

type testMetadata struct {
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

func insertMetadata(t *testing.T, conn driver.Conn, accountID, envID uuid.UUID, m testMetadata) {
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
	batch, err := conn.PrepareBatch(t.Context(), `
INSERT INTO run_metadata
  (account_id, env_id, app_id, app_name, function_id, function_slug, run_id, run_queued_at, span_id, step_id, step_type, scope, kind, is_user, values, created_at)`)
	require.NoError(t, err)
	defer batch.Close()
	require.NoError(t, batch.Append(
		accountID, envID, m.appID, m.appName, m.functionID, m.functionSlug,
		m.runID, m.queuedAt.UTC(), m.spanID, (*string)(nil), m.stepType,
		m.scope, m.kind, m.isUser, string(values), m.createdAt.UTC(),
	))
	require.NoError(t, batch.Send())
}

func insertRun(t *testing.T, conn driver.Conn, accountID, envID, appID, fnID uuid.UUID, runID, slug string, queuedAt time.Time) {
	t.Helper()
	now := queuedAt.UTC()
	ended := now.Add(time.Second)
	batch, err := conn.PrepareBatch(t.Context(), `
INSERT INTO runs
  (account_id, env_id, run_id, queued_at, scheduled_at, started_at, ended_at,
   app_id, app_name, function_id, function_slug, triggering_event_name,
   status, inputs, output, error, attributes, event_ids,
   is_deferred, defer_parent_fn_slug, defer_parent_run_ids, trace_id,
   `+"`sessions.key`, `sessions.id`"+`, ingested_at)`)
	require.NoError(t, err)
	defer batch.Close()
	require.NoError(t, batch.Append(
		accountID, envID, runID, now, now, &now, &ended,
		appID, "app", fnID, slug, "test/event",
		"Completed", []string{}, (*string)(nil), (*string)(nil), map[string]string{}, []string{},
		false, "", []string{}, "trace-"+runID,
		[]string{}, []string{}, ended,
	))
	require.NoError(t, batch.Send())
}

type experimentFixture struct {
	write, read         driver.Conn
	accountID, envID    uuid.UUID
	appID               uuid.UUID
	checkoutFn, otherFn uuid.UUID
	now                 time.Time
}

func (f experimentFixture) run(t *testing.T, runID string, fn uuid.UUID, slug string, queuedAt time.Time) {
	t.Helper()
	insertRun(t, f.write, f.accountID, f.envID, f.appID, fn, runID, slug, queuedAt)
}

func (f experimentFixture) md(t *testing.T, m testMetadata) {
	t.Helper()
	if m.appID == uuid.Nil {
		m.appID = f.appID
	}
	if m.functionID == uuid.Nil {
		m.functionID = f.checkoutFn
	}
	insertMetadata(t, f.write, f.accountID, f.envID, m)
}

func newExperimentFixture(t *testing.T) experimentFixture {
	t.Helper()
	return experimentFixture{
		write: sharedCH.Write, read: sharedCH.Read,
		accountID: uuid.New(), envID: uuid.New(), appID: uuid.New(),
		checkoutFn: uuid.New(), otherFn: uuid.New(),
		now: time.Now().UTC().Truncate(time.Millisecond),
	}
}

func seedExperiments(t *testing.T) experimentFixture {
	f := newExperimentFixture(t)

	selection := func(variant string) map[string]any {
		return map[string]any{
			"name": "checkout", "variant": variant, "selection_strategy": "weighted",
			"available_variants": []string{"a", "b", "c"},
			"variant_weights":    map[string]float64{"a": 0.5, "b": 0.3, "c": 0.2},
		}
	}
	stamp := func(variant string) map[string]any {
		return map[string]any{"name": "checkout", "variant": variant, "selection_strategy": "weighted"}
	}

	t1 := f.now.Add(-3 * time.Hour)
	f.run(t, "r1", f.checkoutFn, "app-checkout", t1)
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-select", kind: "experiment", values: selection("a")})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-step", kind: "experiment", values: stamp("a")})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-step", kind: "score.latency", values: map[string]any{"value": 10}})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-step", kind: "score.latency", values: map[string]any{"value": 999}, createdAt: t1.Add(-time.Second)})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-step", kind: "score", values: map[string]any{
		"ok": map[string]any{"value": true}, "latency": map[string]any{"value": 12345},
	}})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-unrelated", kind: "score.latency", values: map[string]any{"value": 5000}})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-user", kind: "experiment", isUser: true, values: map[string]any{"name": "checkout", "variant": "z"}})

	t2 := f.now.Add(-2 * time.Hour)
	f.run(t, "r2", f.checkoutFn, "app-checkout", t2)
	f.md(t, testMetadata{runID: "r2", queuedAt: t2, spanID: "r2-select", kind: "experiment", values: selection("b")})
	f.md(t, testMetadata{runID: "r2", queuedAt: t2, spanID: "r2-step", kind: "experiment", values: stamp("b")})
	f.md(t, testMetadata{runID: "r2", queuedAt: t2, spanID: "r2-step", kind: "score.latency", values: map[string]any{"value": 30}})
	f.md(t, testMetadata{runID: "r2", queuedAt: t2, spanID: "r2-step", kind: "score.ok", values: map[string]any{"value": false}})

	t3 := f.now.Add(-90 * time.Minute)
	f.run(t, "r3", f.checkoutFn, "app-checkout", t3)
	f.md(t, testMetadata{runID: "r3", queuedAt: t3, spanID: "r3-run", scope: "run", kind: "experiment", values: map[string]any{"name": "checkout", "variant": "b"}})
	f.md(t, testMetadata{runID: "r3", queuedAt: t3, spanID: "r3-run", scope: "run", kind: "score.latency", values: map[string]any{"value": 50, "experiment": "checkout"}})

	t4 := f.now.Add(-time.Hour)
	f.run(t, "r4", f.otherFn, "app-other", t4)
	f.md(t, testMetadata{runID: "r4", queuedAt: t4, spanID: "r4-run", scope: "run", kind: "experiment", values: map[string]any{"name": "pricing", "variant": "x"}})

	// Another env's experiment never surfaces.
	insertMetadata(t, f.write, f.accountID, uuid.New(), testMetadata{
		runID: "r5", queuedAt: t4, appID: f.appID, functionID: f.checkoutFn,
		spanID: "r5", kind: "experiment", values: stamp("a"),
	})

	return f
}

func (f experimentFixture) get(t *testing.T, name string) *dashboards.ExperimentDetail {
	t.Helper()
	d, err := dashboards.GetExperiment(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentOpts{FunctionID: f.checkoutFn, Name: name})
	require.NoError(t, err)
	return d
}

func TestListExperiments(t *testing.T) {
	f := seedExperiments(t)

	res, err := dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{})
	require.NoError(t, err)
	require.False(t, res.HasMore)
	require.Len(t, res.Experiments, 2)

	pricing, checkout := res.Experiments[0], res.Experiments[1]
	require.Equal(t, "pricing", pricing.Name, "most recently seen first")
	require.Equal(t, f.otherFn, pricing.FunctionID)
	require.Equal(t, []string{"x"}, pricing.Variants)
	require.Empty(t, pricing.SelectionStrategy)
	require.Equal(t, 1, pricing.TotalRuns)

	require.Equal(t, "checkout", checkout.Name)
	require.Equal(t, f.checkoutFn, checkout.FunctionID)
	require.Equal(t, dashboards.FunctionRef{Slug: "app-checkout", AppID: f.appID, AppName: "app"}, checkout.Function)
	require.Equal(t, "weighted", checkout.SelectionStrategy)
	require.Equal(t, []string{"a", "b", "c"}, checkout.Variants, "declared variants in order")
	require.Equal(t, 3, checkout.TotalRuns)
	require.True(t, checkout.FirstSeen.Equal(f.now.Add(-3*time.Hour)), checkout.FirstSeen)
	require.True(t, checkout.LastSeen.Equal(f.now.Add(-90*time.Minute)), checkout.LastSeen)
}

func TestListExperiments_FunctionAndTimeRange(t *testing.T) {
	f := seedExperiments(t)

	res, err := dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{FunctionID: f.checkoutFn})
	require.NoError(t, err)
	require.Len(t, res.Experiments, 1)
	require.Equal(t, "checkout", res.Experiments[0].Name)

	res, err = dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{
		FunctionID: f.checkoutFn, From: f.now.Add(-100 * time.Minute), Until: f.now.Add(-80 * time.Minute),
	})
	require.NoError(t, err)
	require.Len(t, res.Experiments, 1)
	require.Equal(t, 1, res.Experiments[0].TotalRuns)
	require.Equal(t, []string{"b"}, res.Experiments[0].Variants, "no selection step in range, so only what was observed")

	_, err = dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{From: f.now, Until: f.now.Add(-time.Hour)})
	var invalid *dashboards.InvalidArgumentError
	require.ErrorAs(t, err, &invalid)
}

func TestListExperiments_Pagination(t *testing.T) {
	f := seedExperiments(t)
	t4 := f.now.Add(-time.Hour)
	f.run(t, "r6", f.checkoutFn, "app-checkout", t4)
	f.md(t, testMetadata{runID: "r6", queuedAt: t4, spanID: "r6-run", scope: "run", kind: "experiment", values: map[string]any{"name": "copy", "variant": "long"}})

	full, err := dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{})
	require.NoError(t, err)
	require.Len(t, full.Experiments, 3)

	var paged []string
	cursor := ""
	for range 5 {
		res, err := dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{Cursor: cursor, Limit: 1})
		require.NoError(t, err)
		for _, e := range res.Experiments {
			paged = append(paged, e.Name)
		}
		if !res.HasMore {
			break
		}
		cursor = res.Experiments[len(res.Experiments)-1].Cursor
	}
	var want []string
	for _, e := range full.Experiments {
		want = append(want, e.Name)
	}
	require.Equal(t, want, paged)

	_, err = dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{Cursor: "nope"})
	var invalid *dashboards.InvalidArgumentError
	require.ErrorAs(t, err, &invalid)
}

func TestGetExperiment(t *testing.T) {
	f := seedExperiments(t)

	d := f.get(t, "checkout")
	require.Equal(t, "checkout", d.Name)
	require.Equal(t, "weighted", d.SelectionStrategy)
	require.Equal(t, []dashboards.ExperimentWeight{{Variant: "a", Weight: 0.5}, {Variant: "b", Weight: 0.3}, {Variant: "c", Weight: 0.2}}, d.Weights)
	require.True(t, d.FirstSeen.Equal(f.now.Add(-3*time.Hour)), d.FirstSeen)
	require.True(t, d.LastSeen.Equal(f.now.Add(-90*time.Minute)), d.LastSeen)

	require.Equal(t, []dashboards.ExperimentVariant{
		{
			Name: "a", RunCount: 1,
			Metrics: []dashboards.ExperimentMetric{
				{Key: "latency", Avg: 10, Min: 10, Max: 10},
				{Key: "ok", Avg: 1, Min: 1, Max: 1},
			},
		},
		{
			Name: "b", RunCount: 2,
			Metrics: []dashboards.ExperimentMetric{
				{Key: "latency", Avg: 40, Min: 30, Max: 50},
				{Key: "ok", Avg: 0, Min: 0, Max: 0},
			},
		},
	}, d.Variants)
}

func TestGetExperiment_StrategyChange(t *testing.T) {
	f := seedExperiments(t)
	t6 := f.now.Add(-30 * time.Minute)
	f.run(t, "r6", f.checkoutFn, "app-checkout", t6)
	f.md(t, testMetadata{runID: "r6", queuedAt: t6, spanID: "r6-select", kind: "experiment", values: map[string]any{
		"name": "checkout", "variant": "a", "selection_strategy": "fixed", "available_variants": []string{"a", "b", "c"},
	}})

	d := f.get(t, "checkout")
	require.Equal(t, "fixed", d.SelectionStrategy)
	require.Empty(t, d.Weights)
}

func TestGetExperiment_NotFound(t *testing.T) {
	f := seedExperiments(t)

	d := f.get(t, "pricing")
	require.Empty(t, d.Variants)

	_, err := dashboards.GetExperiment(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentOpts{Name: "checkout"})
	var invalid *dashboards.InvalidArgumentError
	require.ErrorAs(t, err, &invalid)
}

func TestGetExperiment_TwoExperimentsOnOneRun(t *testing.T) {
	f := newExperimentFixture(t)
	t1 := f.now.Add(-time.Hour)
	f.run(t, "r7", f.checkoutFn, "app-checkout", t1)
	run := func(kind string, values any, at time.Duration) {
		f.md(t, testMetadata{runID: "r7", queuedAt: t1, spanID: "r7-run", scope: "run", kind: kind, values: values, createdAt: t1.Add(at)})
	}
	run("experiment", map[string]any{"name": "A", "variant": "a1"}, 1*time.Second)
	run("score.qa", map[string]any{"value": 1, "experiment": "A"}, 2*time.Second)
	run("experiment", map[string]any{"name": "B", "variant": "b1"}, 3*time.Second)
	run("score.qb", map[string]any{"value": 2, "experiment": "B"}, 4*time.Second)
	run("experiment", map[string]any{"name": "A", "variant": "a1"}, 5*time.Second)
	run("score.qc", map[string]any{"value": 3, "experiment": "A"}, 6*time.Second)

	require.Equal(t, []dashboards.ExperimentVariant{{
		Name: "a1", RunCount: 1,
		Metrics: []dashboards.ExperimentMetric{{Key: "qa", Avg: 1, Min: 1, Max: 1}, {Key: "qc", Avg: 3, Min: 3, Max: 3}},
	}}, f.get(t, "A").Variants)
	require.Equal(t, []dashboards.ExperimentVariant{{
		Name: "b1", RunCount: 1,
		Metrics: []dashboards.ExperimentMetric{{Key: "qb", Avg: 2, Min: 2, Max: 2}},
	}}, f.get(t, "B").Variants)

	res, err := dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{})
	require.NoError(t, err)
	var names []string
	for _, e := range res.Experiments {
		names = append(names, e.Name)
		require.Equal(t, 1, e.TotalRuns)
	}
	require.ElementsMatch(t, []string{"A", "B"}, names)
}

func TestGetExperiment_ScoreBeforeStamp(t *testing.T) {
	f := newExperimentFixture(t)
	t1 := f.now.Add(-time.Hour)
	f.run(t, "r1", f.checkoutFn, "app-checkout", t1)
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-step", kind: "score.q", values: map[string]any{"value": 4}, createdAt: t1.Add(time.Second)})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-step", kind: "experiment", values: map[string]any{"name": "A", "variant": "a1"}, createdAt: t1.Add(2 * time.Second)})

	require.Equal(t, []dashboards.ExperimentVariant{{
		Name: "a1", RunCount: 1, Metrics: []dashboards.ExperimentMetric{{Key: "q", Avg: 4, Min: 4, Max: 4}},
	}}, f.get(t, "A").Variants)
}

func TestGetExperiment_NonFiniteScores(t *testing.T) {
	f := newExperimentFixture(t)
	t1 := f.now.Add(-time.Hour)
	f.run(t, "r1", f.checkoutFn, "app-checkout", t1)
	exp := map[string]any{"name": "A", "variant": "v"}
	for _, span := range []string{"s1", "s2", "s3"} {
		f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: span, kind: "experiment", values: exp})
		f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: span, kind: "score.big", values: map[string]any{"value": math.MaxFloat64}})
		f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: span, kind: "score.neg_big", values: map[string]any{"value": -math.MaxFloat64}})
		f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: span, kind: "score.nan", values: map[string]any{"value": "nan"}})
		f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: span, kind: "score.inf", values: map[string]any{"value": "inf"}})
		f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: span, kind: "score.str", values: map[string]any{"value": "12"}})
	}
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "s1", kind: "score.ok", values: map[string]any{"value": 2}})

	require.Equal(t, []dashboards.ExperimentVariant{{
		Name: "v", RunCount: 1,
		Metrics: []dashboards.ExperimentMetric{
			{Key: "big", Avg: math.MaxFloat64, Min: math.MaxFloat64, Max: math.MaxFloat64},
			{Key: "neg_big", Avg: -math.MaxFloat64, Min: -math.MaxFloat64, Max: -math.MaxFloat64},
			{Key: "ok", Avg: 2, Min: 2, Max: 2},
		},
	}}, f.get(t, "A").Variants)
}

func TestExperiments_MalformedSelection(t *testing.T) {
	f := newExperimentFixture(t)
	t1 := f.now.Add(-time.Hour)
	f.run(t, "r1", f.checkoutFn, "app-checkout", t1)
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "r1-select", kind: "experiment", values: map[string]any{
		"name": "A", "variant": "v", "selection_strategy": "weighted",
		"available_variants": []any{"v", nil, 3, "w"},
		"variant_weights":    map[string]any{"v": 1, "w": nil, "x": "abc"},
	}})

	res, err := dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{})
	require.NoError(t, err)
	require.Len(t, res.Experiments, 1)
	require.Equal(t, []string{"v", "w"}, res.Experiments[0].Variants)

	d := f.get(t, "A")
	require.Equal(t, "weighted", d.SelectionStrategy)
	require.Equal(t, []dashboards.ExperimentWeight{{Variant: "v", Weight: 1}}, d.Weights)
}

func TestExperiments_Nested(t *testing.T) {
	f := newExperimentFixture(t)
	t1 := f.now.Add(-time.Hour)
	f.run(t, "r1", f.checkoutFn, "app-checkout", t1)
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "outer-select", kind: "experiment", values: map[string]any{
		"name": "outer", "variant": "o1", "selection_strategy": "fixed", "available_variants": []string{"o1", "o2"},
	}})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "inner-select", kind: "experiment", createdAt: t1.Add(time.Second), values: map[string]any{
		"name": "inner", "variant": "i1", "selection_strategy": "weighted", "available_variants": []string{"i1", "i2"},
		"variant_weights": map[string]float64{"i1": 0.7, "i2": 0.3},
	}})
	f.md(t, testMetadata{runID: "r1", queuedAt: t1, spanID: "inner-select", kind: "experiment", createdAt: t1.Add(time.Second + time.Millisecond), values: map[string]any{
		"name": "outer", "variant": "o1", "selection_strategy": "fixed",
	}})

	d := f.get(t, "inner")
	require.Equal(t, "weighted", d.SelectionStrategy)
	require.Equal(t, []dashboards.ExperimentWeight{{Variant: "i1", Weight: 0.7}, {Variant: "i2", Weight: 0.3}}, d.Weights)
	require.Equal(t, "fixed", f.get(t, "outer").SelectionStrategy)

	res, err := dashboards.ListExperiments(t.Context(), f.read, f.accountID, f.envID, dashboards.ExperimentsOpts{})
	require.NoError(t, err)
	variants := map[string][]string{}
	for _, e := range res.Experiments {
		variants[e.Name] = e.Variants
	}
	require.Equal(t, map[string][]string{"inner": {"i1", "i2"}, "outer": {"o1", "o2"}}, variants)
}

func TestGetExperiment_SharedScoreKeyAndSubMillisecondAttribution(t *testing.T) {
	f := newExperimentFixture(t)
	t1 := f.now.Add(-time.Hour)
	f.run(t, "r-subms", f.checkoutFn, "app-checkout", t1)
	emit := func(kind string, values any, offset time.Duration) {
		f.md(t, testMetadata{
			runID: "r-subms", queuedAt: t1, spanID: "r-subms-run",
			scope: "run", kind: kind, values: values, createdAt: t1.Add(offset),
		})
	}

	// Simulate two experiments scored with the SAME score key ("accuracy") and
	// distinct keys within the same millisecond (microsecond-spaced), plus an
	// unrelated ordinary run-scoped score emitted before any experiment that
	// must never contaminate either experiment's metrics.
	emit("score.unrelated_before", map[string]any{"value": 99}, 0*time.Microsecond)
	emit("experiment", map[string]any{"name": "exp-a", "variant": "va"}, 1*time.Microsecond)
	emit("score.accuracy", map[string]any{"value": 0.9, "experiment": "exp-a"}, 2*time.Microsecond)
	emit("score.only_a", map[string]any{"value": 10, "experiment": "exp-a"}, 3*time.Microsecond)
	emit("experiment", map[string]any{"name": "exp-b", "variant": "vb"}, 4*time.Microsecond)
	emit("score.accuracy", map[string]any{"value": 0.2, "experiment": "exp-b"}, 5*time.Microsecond)
	emit("score.only_b", map[string]any{"value": 20, "experiment": "exp-b"}, 6*time.Microsecond)
	// A later unlabelled run-level score with the same key must never overwrite
	// an explicitly attributed experiment score.
	emit("score.accuracy", map[string]any{"value": 0.01}, 7*time.Microsecond)

	require.Equal(t, []dashboards.ExperimentVariant{{
		Name: "va", RunCount: 1,
		Metrics: []dashboards.ExperimentMetric{
			{Key: "accuracy", Avg: 0.9, Min: 0.9, Max: 0.9},
			{Key: "only_a", Avg: 10, Min: 10, Max: 10},
		},
	}}, f.get(t, "exp-a").Variants)

	require.Equal(t, []dashboards.ExperimentVariant{{
		Name: "vb", RunCount: 1,
		Metrics: []dashboards.ExperimentMetric{
			{Key: "accuracy", Avg: 0.2, Min: 0.2, Max: 0.2},
			{Key: "only_b", Avg: 20, Min: 20, Max: 20},
		},
	}}, f.get(t, "exp-b").Variants)
}

func TestGetExperiment_SDKAndLegacyRunScopedScores(t *testing.T) {
	f := newExperimentFixture(t)
	t1 := f.now.Add(-time.Hour)
	f.run(t, "r-sdk", f.checkoutFn, "app-checkout", t1)
	emit := func(kind string, values any, offset time.Duration) {
		f.md(t, testMetadata{
			runID: "r-sdk", queuedAt: t1, spanID: "r-sdk-run",
			scope: "run", kind: kind, values: values, createdAt: t1.Add(offset),
		})
	}

	// Ordinary run score before any experiment assignment must not contaminate.
	emit("score.pre_experiment", map[string]any{"value": 99}, 0*time.Second)

	// SDK inngest.score.experiment() writes experiment first, then an unlabelled
	// score.<name> row on scope="run" without an "experiment" field.
	emit("experiment", map[string]any{"name": "sdk-exp", "variant": "control"}, 1*time.Second)
	emit("score.quality", map[string]any{"value": 0.85}, 2*time.Second)

	// Legacy bare kind="score" format on scope="run" must also aggregate.
	emit("score", map[string]any{"legacy_ok": map[string]any{"value": true}}, 3*time.Second)

	// Experiment ID with single quote must also bind cleanly.
	f.run(t, "r-quote", f.checkoutFn, "app-checkout", t1.Add(time.Minute))
	f.md(t, testMetadata{
		runID: "r-quote", queuedAt: t1.Add(time.Minute), spanID: "r-quote-run",
		scope: "run", kind: "experiment", values: map[string]any{"name": "customer's-checkout", "variant": "v1"},
		createdAt: t1.Add(time.Minute + time.Second),
	})
	f.md(t, testMetadata{
		runID: "r-quote", queuedAt: t1.Add(time.Minute), spanID: "r-quote-run",
		scope: "run", kind: "score.conv", values: map[string]any{"value": 1, "experiment": "customer's-checkout"},
		createdAt: t1.Add(time.Minute + 2*time.Second),
	})

	require.Equal(t, []dashboards.ExperimentVariant{{
		Name: "control", RunCount: 1,
		Metrics: []dashboards.ExperimentMetric{
			{Key: "legacy_ok", Avg: 1, Min: 1, Max: 1},
			{Key: "quality", Avg: 0.85, Min: 0.85, Max: 0.85},
		},
	}}, f.get(t, "sdk-exp").Variants)

	require.Equal(t, []dashboards.ExperimentVariant{{
		Name: "v1", RunCount: 1,
		Metrics: []dashboards.ExperimentMetric{
			{Key: "conv", Avg: 1, Min: 1, Max: 1},
		},
	}}, f.get(t, "customer's-checkout").Variants)
}
