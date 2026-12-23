package query

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/tracing/meta"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestWrapAndFlatSpans(t *testing.T) {
	fake := &fakeManager{
		apps: map[string]*cqrs.App{
			"delegated": {ID: uuid.New(), Name: "delegated"},
		},
	}
	m := Wrap(fake, nil, uuid.New(), uuid.New()).(*Manager)
	require.True(t, m.FlatSpans())

	app, err := m.GetAppByName(t.Context(), uuid.New(), "delegated")
	require.NoError(t, err)
	require.Equal(t, "delegated", app.Name)
}

func TestGetTraceRunLifecycleOpenToClosed(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	queuedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	startedAt := queuedAt.Add(500 * time.Millisecond)
	endedAt := startedAt.Add(750 * time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(queuedAt), rand.Reader)
	evt1 := ulid.MustNew(ulid.Timestamp(queuedAt), rand.Reader)
	evt2 := ulid.MustNew(ulid.Timestamp(queuedAt), rand.Reader)
	traceID := "trace-lifecycle-1"

	// 1. Queued (open_runs)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		AppName: "my-app", FunctionSlug: "my-fn",
		RunID: runID, TraceID: traceID, Name: tracingv3.SpanNameRunQueued,
		QueuedAt: queuedAt, Status: enums.StepStatusQueued,
		EventIDs: []string{evt1.String(), evt2.String()},
		Inputs:   json.RawMessage(`[{"name":"app/test","data":{"k":"v"}}]`),
	})

	r, err := m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: runID})
	require.NoError(t, err)
	require.Equal(t, enums.RunStatusScheduled, r.Status)
	require.Equal(t, accountID, r.AccountID)
	require.Equal(t, envID, r.WorkspaceID)
	require.Equal(t, appID, r.AppID)
	require.Equal(t, fnID, r.FunctionID)
	require.Equal(t, runID.String(), r.RunID)
	require.Equal(t, traceID, r.TraceID)
	require.Equal(t, []string{evt1.String(), evt2.String()}, r.TriggerIDs)
	require.Equal(t, "my-app", r.AppName)
	require.Equal(t, "my-fn", r.FunctionSlug)
	require.True(t, r.StartedAt.IsZero())
	require.True(t, r.EndedAt.IsZero())
	require.Nil(t, r.Output)

	// 2. Started (open_runs FINAL supersedes queued)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		AppName: "my-app", FunctionSlug: "my-fn",
		RunID: runID, TraceID: traceID, Name: tracingv3.SpanNameRunStarted,
		QueuedAt: queuedAt, StartedAt: &startedAt, Status: enums.StepStatusRunning,
		EventIDs: []string{evt1.String(), evt2.String()},
		Inputs:   json.RawMessage(`[{"name":"app/test","data":{"k":"v"}}]`),
	})

	r, err = m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: runID})
	require.NoError(t, err)
	require.Equal(t, enums.RunStatusRunning, r.Status)
	require.WithinDuration(t, startedAt, r.StartedAt, time.Millisecond)
	require.True(t, r.EndedAt.IsZero())

	// 3. Finished (runs + open_runs_final_mv hides open_runs arm)
	out := `{"data":"done"}`
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		AppName: "my-app", FunctionSlug: "my-fn",
		RunID: runID, TraceID: traceID, Name: tracingv3.SpanNameRun,
		QueuedAt: queuedAt, StartedAt: &startedAt, EndedAt: &endedAt,
		Status: enums.StepStatusCompleted,
		EventIDs: []string{evt1.String(), evt2.String()},
		Inputs:   json.RawMessage(`[{"name":"app/test","data":{"k":"v"}}]`),
		OutputEnvelope: &out,
	})

	r, err = m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: runID})
	require.NoError(t, err)
	require.Equal(t, enums.RunStatusCompleted, r.Status)
	require.WithinDuration(t, startedAt, r.StartedAt, time.Millisecond)
	require.WithinDuration(t, endedAt, r.EndedAt, time.Millisecond)
	require.Equal(t, out, string(r.Output))
	require.Equal(t, []string{evt1.String(), evt2.String()}, r.TriggerIDs)

	// Verify GetTraceRunsCount counts the transitioned run exactly once (not duplicated between runs & open_runs).
	count, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID: accountID, WorkspaceID: envID,
			TimeField: enums.TraceRunTimeQueuedAt,
			From:      queuedAt.Add(-time.Minute), Until: queuedAt.Add(time.Minute),
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestGetTraceRunNotFoundAndCronAndDeferred(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	_, err := m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: ulid.MustNew(ulid.Now(), rand.Reader)})
	require.Error(t, err)
	require.Contains(t, err.Error(), "run not found")

	now := time.Now().UTC().Truncate(time.Millisecond)

	// Cron run: no event_ids, not deferred.
	cronRunID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, RunID: cronRunID,
		Name: tracingv3.SpanNameRunQueued, QueuedAt: now, Status: enums.StepStatusQueued,
	})
	cronRun, err := m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: cronRunID})
	require.NoError(t, err)
	require.Nil(t, cronRun.TriggerIDs)
	require.False(t, cronRun.IsDeferred)
	require.Empty(t, cronRun.DeferParentFunctionSlug)

	// Deferred run: is_deferred = true, defer_parent_fn_slug set.
	deferredRunID := ulid.MustNew(ulid.Timestamp(now.Add(10*time.Millisecond)), rand.Reader)
	parentRunID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, RunID: deferredRunID,
		Name: tracingv3.SpanNameRunQueued, QueuedAt: now.Add(10 * time.Millisecond),
		Status: enums.StepStatusQueued, DeferParentFnSlug: "parent-fn",
		DeferParentRunIDs: []string{parentRunID.String()},
	})
	defRun, err := m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: deferredRunID})
	require.NoError(t, err)
	require.True(t, defRun.IsDeferred)
	require.Equal(t, "parent-fn", defRun.DeferParentFunctionSlug)
}

func TestGetTraceRunsFiltersAndAppFnResolution(t *testing.T) {
	ctx := t.Context()
	accountID, envID := uuid.New(), uuid.New()
	app1, app2 := uuid.New(), uuid.New()
	fn1, fn2 := uuid.New(), uuid.New()

	fake := &fakeManager{
		apps: map[string]*cqrs.App{
			"app-one": {ID: app1, Name: "app-one"},
			"app-two": {ID: app2, Name: "app-two"},
		},
		functions: []*cqrs.Function{
			{ID: fn1, Slug: "fn-one"},
			{ID: fn2, Slug: "fn-two"},
		},
	}
	m, ins := newTestManager(t, fake, accountID, envID)

	base := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Millisecond)
	evt1 := ulid.MustNew(ulid.Timestamp(base), rand.Reader)
	evt2 := ulid.MustNew(ulid.Timestamp(base), rand.Reader)

	// Run 1: closed, completed, app1/fn1, evt1, deferred
	run1 := ulid.MustNew(ulid.Timestamp(base), rand.Reader)
	s1 := base.Add(10 * time.Millisecond)
	e1 := base.Add(100 * time.Millisecond)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: app1, FunctionID: fn1,
		RunID: run1, Name: tracingv3.SpanNameRun,
		QueuedAt: base, StartedAt: &s1, EndedAt: &e1,
		Status: enums.StepStatusCompleted, EventIDs: []string{evt1.String()},
		DeferParentFnSlug: "parent",
	})

	// Run 2: open, running, app2/fn2, evt2, not deferred
	run2 := ulid.MustNew(ulid.Timestamp(base.Add(time.Second)), rand.Reader)
	s2 := base.Add(time.Second + 50*time.Millisecond)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: app2, FunctionID: fn2,
		RunID: run2, Name: tracingv3.SpanNameRunStarted,
		QueuedAt: base.Add(time.Second), StartedAt: &s2,
		Status: enums.StepStatusRunning, EventIDs: []string{evt2.String()},
	})

	// Run 3: closed, failed, app1/fn2
	run3 := ulid.MustNew(ulid.Timestamp(base.Add(2*time.Second)), rand.Reader)
	s3 := base.Add(2*time.Second + 10*time.Millisecond)
	e3 := base.Add(2*time.Second + 50*time.Millisecond)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: app1, FunctionID: fn2,
		RunID: run3, Name: tracingv3.SpanNameRun,
		QueuedAt: base.Add(2 * time.Second), StartedAt: &s3, EndedAt: &e3,
		Status: enums.StepStatusFailed,
	})

	baseFilter := cqrs.GetTraceRunFilter{
		AccountID: accountID, WorkspaceID: envID,
		TimeField: enums.TraceRunTimeQueuedAt,
		From:      base.Add(-time.Minute), Until: base.Add(time.Minute),
	}

	// All 3 runs (closed + open)
	got, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: baseFilter, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 3)

	cnt, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: baseFilter})
	require.NoError(t, err)
	require.Equal(t, 3, cnt)

	// Filter by status (Running -> open_runs only)
	fRunning := baseFilter
	fRunning.Status = []enums.RunStatus{enums.RunStatusRunning}
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fRunning, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, run2.String(), got[0].RunID)

	// Filter by status (Completed + Failed -> closed runs)
	fClosed := baseFilter
	fClosed.Status = []enums.RunStatus{enums.RunStatusCompleted, enums.RunStatusFailed}
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fClosed, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 2)

	// Filter by AppName
	fApp := baseFilter
	fApp.AppName = []string{"app-one"}
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fApp, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 2)

	// Filter by FunctionSlug
	fFn := baseFilter
	fFn.FunctionSlug = []string{"fn-one"}
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fFn, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, run1.String(), got[0].RunID)

	// Unmatched AppName / FunctionSlug returns empty without error
	fNoApp := baseFilter
	fNoApp.AppName = []string{"missing-app"}
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fNoApp, Items: 40})
	require.NoError(t, err)
	require.Empty(t, got)
	cnt, err = m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: fNoApp})
	require.NoError(t, err)
	require.Equal(t, 0, cnt)

	fNoFn := baseFilter
	fNoFn.FunctionSlug = []string{"missing-fn"}
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fNoFn, Items: 40})
	require.NoError(t, err)
	require.Empty(t, got)

	// Filter by EventID
	fEvt := baseFilter
	fEvt.EventID = []ulid.ULID{evt2, ulid.Make()}
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fEvt, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, run2.String(), got[0].RunID)

	// Filter by IsDeferred true / false
	fDefTrue := baseFilter
	fDefTrue.IsDeferred = new(true)
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fDefTrue, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, run1.String(), got[0].RunID)

	fDefFalse := baseFilter
	fDefFalse.IsDeferred = new(false)
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fDefFalse, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 2)

	// Filter by TimeField = EndedAt (excludes open run2!)
	fEnded := baseFilter
	fEnded.TimeField = enums.TraceRunTimeEndedAt
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fEnded, Items: 40})
	require.NoError(t, err)
	require.Len(t, got, 2)

	// Propagates underlying app resolution errors
	errMgr, _ := newTestManager(t, &fakeManager{appErr: errors.New("db-down")}, accountID, envID)
	_, err = errMgr.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fApp, Items: 40})
	require.ErrorContains(t, err, "db-down")
}

func TestGetTraceRunsCursorPaginationAscAndDesc(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	base := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Millisecond)

	// 5 runs: runs 1 & 2 share the exact same millisecond queued_at to test
	// run_id ASC tiebreaking across page boundaries, plus mix open & closed runs!
	timestamps := []time.Time{
		base,
		base.Add(10 * time.Millisecond),
		base.Add(10 * time.Millisecond),
		base.Add(20 * time.Millisecond),
		base.Add(30 * time.Millisecond),
	}
	runIDs := make([]ulid.ULID, 5)
	for i, ts := range timestamps {
		runIDs[i] = ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
	}
	// Ensure runIDs[1] < runIDs[2] lexicographically so expected order is deterministic.
	if runIDs[1].String() > runIDs[2].String() {
		runIDs[1], runIDs[2] = runIDs[2], runIDs[1]
	}

	for i, id := range runIDs {
		ts := timestamps[i]
		if i%2 == 0 {
			ended := ts.Add(5 * time.Millisecond)
			insertRunSpan(t, ctx, ins, runSpanSeed{
				AccountID: accountID, EnvID: envID, RunID: id,
				Name: tracingv3.SpanNameRun, QueuedAt: ts, EndedAt: &ended,
				Status: enums.StepStatusCompleted,
			})
		} else {
			insertRunSpan(t, ctx, ins, runSpanSeed{
				AccountID: accountID, EnvID: envID, RunID: id,
				Name: tracingv3.SpanNameRunQueued, QueuedAt: ts,
				Status: enums.StepStatusQueued,
			})
		}
	}

	filter := cqrs.GetTraceRunFilter{
		AccountID: accountID, WorkspaceID: envID,
		TimeField: enums.TraceRunTimeQueuedAt,
		From:      base.Add(-time.Minute), Until: base.Add(time.Minute),
	}

	// DESC order: 4, 3, 1, 2 (tied ts -> run_id ASC), 0
	wantDesc := []string{
		runIDs[4].String(), runIDs[3].String(),
		runIDs[1].String(), runIDs[2].String(),
		runIDs[0].String(),
	}
	var gotDesc []string
	cursor := ""
	for page := 0; page < 10; page++ {
		runs, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{
			Filter: filter, Items: 2, Cursor: cursor,
			Order: []cqrs.GetTraceRunOrder{{Field: enums.TraceRunTimeQueuedAt, Direction: enums.TraceRunOrderDesc}},
		})
		require.NoError(t, err)
		for _, r := range runs {
			gotDesc = append(gotDesc, r.RunID)
		}
		if len(runs) < 2 {
			break
		}
		cursor = runs[len(runs)-1].Cursor
	}
	require.Equal(t, wantDesc, gotDesc)

	// ASC order: 0, 1, 2, 3, 4
	wantAsc := []string{
		runIDs[0].String(),
		runIDs[1].String(), runIDs[2].String(),
		runIDs[3].String(), runIDs[4].String(),
	}
	var gotAsc []string
	cursor = ""
	for page := 0; page < 10; page++ {
		runs, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{
			Filter: filter, Items: 2, Cursor: cursor,
			Order: []cqrs.GetTraceRunOrder{{Field: enums.TraceRunTimeQueuedAt, Direction: enums.TraceRunOrderAsc}},
		})
		require.NoError(t, err)
		for _, r := range runs {
			gotAsc = append(gotAsc, r.RunID)
		}
		if len(runs) < 2 {
			break
		}
		cursor = runs[len(runs)-1].Cursor
	}
	require.Equal(t, wantAsc, gotAsc)
}

func TestGetTraceRunsByTriggerIDViaLookup(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	triggerEvt := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	otherEvt := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	// Run 1: closed run triggered by triggerEvt (earlier)
	run1 := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	ended1 := now.Add(50 * time.Millisecond)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, RunID: run1,
		Name: tracingv3.SpanNameRunQueued, QueuedAt: now,
		Status: enums.StepStatusQueued, EventIDs: []string{triggerEvt.String()},
	})
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, RunID: run1,
		Name: tracingv3.SpanNameRun, QueuedAt: now, EndedAt: &ended1,
		Status: enums.StepStatusCompleted, EventIDs: []string{triggerEvt.String()},
	})

	// Run 2: open run triggered by triggerEvt (later)
	run2 := ulid.MustNew(ulid.Timestamp(now.Add(100*time.Millisecond)), rand.Reader)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, RunID: run2,
		Name: tracingv3.SpanNameRunQueued, QueuedAt: now.Add(100 * time.Millisecond),
		Status: enums.StepStatusQueued, EventIDs: []string{triggerEvt.String()},
	})

	// Run 3: triggered by a different event
	run3 := ulid.MustNew(ulid.Timestamp(now.Add(200*time.Millisecond)), rand.Reader)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, RunID: run3,
		Name: tracingv3.SpanNameRunQueued, QueuedAt: now.Add(200 * time.Millisecond),
		Status: enums.StepStatusQueued, EventIDs: []string{otherEvt.String()},
	})

	runs, err := m.GetTraceRunsByTriggerID(ctx, triggerEvt)
	require.NoError(t, err)
	require.Len(t, runs, 2)
	require.Equal(t, run1.String(), runs[0].RunID)
	require.Equal(t, enums.RunStatusCompleted, runs[0].Status)
	require.Equal(t, run2.String(), runs[1].RunID)
	require.Equal(t, enums.RunStatusScheduled, runs[1].Status)

	// Unknown trigger returns empty slice
	empty, err := m.GetTraceRunsByTriggerID(ctx, ulid.MustNew(ulid.Timestamp(now), rand.Reader))
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestGetTraceRunsDeduplicatesDuplicateAndSplitRuns(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	base := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
	started := base.Add(10 * time.Millisecond)
	ended := base.Add(100 * time.Millisecond)

	// Run 1: two duplicate executor.run spans in `runs` (plain MergeTree).
	run1 := ulid.MustNew(ulid.Timestamp(base), rand.Reader)
	outV1 := `{"data":{"rev":1}}`
	outV2 := `{"data":{"rev":2}}`
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: run1, SpanID: "span-run1-a", Name: tracingv3.SpanNameRun,
		QueuedAt: base, StartedAt: &started, EndedAt: &ended,
		Status: enums.StepStatusCompleted,
		Inputs: json.RawMessage(`[{"name":"dup/test","data":{"k":"v"}}]`),
		OutputEnvelope: &outV1,
	})
	time.Sleep(5 * time.Millisecond) // ensure strictly newer ingested_at on second duplicate
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: run1, SpanID: "span-run1-b", Name: tracingv3.SpanNameRun,
		QueuedAt: base, StartedAt: &started, EndedAt: &ended,
		Status: enums.StepStatusCompleted,
		Inputs: json.RawMessage(`[{"name":"dup/test","data":{"k":"v"}}]`),
		OutputEnvelope: &outV2,
	})

	// Run 2: exists in open_runs FINAL (ended_at IS NULL) AND in `runs` via an
	// executor.run span missing _inngest.ended_at (so open_runs_final_mv does not
	// hide the open arm). Closed arm (_src = 0) must win and produce 1 row.
	run2 := ulid.MustNew(ulid.Timestamp(base.Add(time.Second)), rand.Reader)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: run2, SpanID: "span-run2-queued", Name: tracingv3.SpanNameRunQueued,
		QueuedAt: base.Add(time.Second), Status: enums.StepStatusQueued,
		Inputs: json.RawMessage(`[{"name":"dup/test","data":{"k":"v"}}]`),
	})
	outRun2 := `{"data":{"rev":9}}`
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: run2, SpanID: "span-run2-final-no-end", Name: tracingv3.SpanNameRun,
		QueuedAt: base.Add(time.Second), StartedAt: &started, EndedAt: nil,
		Status: enums.StepStatusCompleted,
		Inputs: json.RawMessage(`[{"name":"dup/test","data":{"k":"v"}}]`),
		OutputEnvelope: &outRun2,
	})

	filter := cqrs.GetTraceRunFilter{
		AccountID: accountID, WorkspaceID: envID,
		TimeField: enums.TraceRunTimeQueuedAt,
		From:      base.Add(-time.Minute), Until: base.Add(time.Minute),
	}

	// Non-CEL path: GetTraceRuns & GetTraceRunsCount
	got, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: filter, Items: 20})
	require.NoError(t, err)
	require.Len(t, got, 2, "duplicate runs must be deduplicated by run_id")
	byID := map[string]*cqrs.TraceRun{}
	for _, r := range got {
		byID[r.RunID] = r
	}
	require.Equal(t, outV2, string(byID[run1.String()].Output), "latest ingested_at closed row must win")
	require.Equal(t, enums.RunStatusCompleted, byID[run2.String()].Status, "closed arm must beat open arm")
	require.Equal(t, outRun2, string(byID[run2.String()].Output))

	cnt, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: filter})
	require.NoError(t, err)
	require.Equal(t, 2, cnt)

	// Event-CEL path (goes through countTraceRunsInGo without output columns)
	evFilter := filter
	evFilter.CEL = `event.data.k == "v"`
	gotCEL, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: evFilter, Items: 20})
	require.NoError(t, err)
	require.Len(t, gotCEL, 2)
	cntCEL, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: evFilter})
	require.NoError(t, err)
	require.Equal(t, 2, cntCEL)

	// Output-CEL path (goes through countTraceRunsInGo without inputs column)
	outFilter := filter
	outFilter.CEL = `output.rev >= 1`
	gotOut, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: outFilter, Items: 20})
	require.NoError(t, err)
	require.Len(t, gotOut, 2)
	cntOut, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: outFilter})
	require.NoError(t, err)
	require.Equal(t, 2, cntOut)

	// Stale revision predicate: run1's rev 1 had output.rev == 1, superseded by rev 2.
	// Filtering output.rev == 1 must NOT resurrect rev 1 in either listing or counting.
	staleOutFilter := filter
	staleOutFilter.CEL = `output.rev == 1`
	gotStaleOut, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: staleOutFilter, Items: 20})
	require.NoError(t, err)
	require.Empty(t, gotStaleOut)
	cntStaleOut, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: staleOutFilter})
	require.NoError(t, err)
	require.Equal(t, 0, cntStaleOut)

	// Stale terminal status revision: rev 1 Failed superseded by rev 2 Completed.
	// Terminal-only Status=[Failed] filter must NOT resurrect rev 1.
	run3 := ulid.MustNew(ulid.Timestamp(base.Add(2*time.Second)), rand.Reader)
	triggerID := ulid.MustNew(ulid.Timestamp(base), rand.Reader)
	outV3Old := `{"data":{"rev":10}}`
	outV3New := `{"data":{"rev":20}}`
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: run3, SpanID: "span-run3-queued", Name: tracingv3.SpanNameRunQueued,
		QueuedAt: base.Add(2 * time.Second), Status: enums.StepStatusQueued,
		EventIDs: []string{triggerID.String()},
	})
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: run3, SpanID: "span-run3-a", Name: tracingv3.SpanNameRun,
		QueuedAt: base.Add(2 * time.Second), StartedAt: &started, EndedAt: &ended,
		Status: enums.StepStatusFailed, EventIDs: []string{triggerID.String()},
		OutputEnvelope: &outV3Old,
	})
	time.Sleep(5 * time.Millisecond)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: run3, SpanID: "span-run3-b", Name: tracingv3.SpanNameRun,
		QueuedAt: base.Add(2 * time.Second), StartedAt: &started, EndedAt: &ended,
		Status: enums.StepStatusCompleted, EventIDs: []string{triggerID.String()},
		OutputEnvelope: &outV3New,
	})

	failedFilter := filter
	failedFilter.Status = []enums.RunStatus{enums.RunStatusFailed}
	gotFailed, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: failedFilter, Items: 20})
	require.NoError(t, err)
	require.Empty(t, gotFailed)
	cntFailed, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: failedFilter})
	require.NoError(t, err)
	require.Equal(t, 0, cntFailed)

	// GetTraceRunsByTriggerID must also deterministically pick the latest closed revision.
	byTrigger, err := m.GetTraceRunsByTriggerID(ctx, triggerID)
	require.NoError(t, err)
	require.Len(t, byTrigger, 1)
	require.Equal(t, enums.RunStatusCompleted, byTrigger[0].Status)
	require.Equal(t, outV3New, string(byTrigger[0].Output))
}

func TestGetTraceRunsUnknownOnlyStatusReturnsEmpty(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	ended := now.Add(10 * time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, RunID: runID,
		Name: tracingv3.SpanNameRun, QueuedAt: now, EndedAt: &ended,
		Status: enums.StepStatusCompleted,
	})

	baseFilter := cqrs.GetTraceRunFilter{
		AccountID: accountID, WorkspaceID: envID,
		TimeField: enums.TraceRunTimeQueuedAt,
		From:      now.Add(-time.Minute), Until: now.Add(time.Minute),
	}

	// Unknown-only status filter must return empty / 0 instead of dropping the filter.
	fUnknown := baseFilter
	fUnknown.Status = []enums.RunStatus{enums.RunStatusUnknown, enums.RunStatus(999)}
	got, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fUnknown, Items: 20})
	require.NoError(t, err)
	require.Empty(t, got)

	cnt, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: fUnknown})
	require.NoError(t, err)
	require.Equal(t, 0, cnt)

	// Unknown + valid status still matches the valid status.
	fMixed := baseFilter
	fMixed.Status = []enums.RunStatus{enums.RunStatusUnknown, enums.RunStatusCompleted}
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: fMixed, Items: 20})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, runID.String(), got[0].RunID)
}

func TestCountTraceRunsInGoScanCap(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	for i := range 5 {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		ended := ts.Add(time.Millisecond)
		insertRunSpan(t, ctx, ins, runSpanSeed{
			AccountID: accountID, EnvID: envID,
			RunID: ulid.MustNew(ulid.Timestamp(ts), rand.Reader),
			Name:  tracingv3.SpanNameRun, QueuedAt: ts, EndedAt: &ended,
			Status: enums.StepStatusCompleted,
			Inputs: json.RawMessage(`[{"name":"cap/test","data":{"n":1}}]`),
		})
	}

	orig := maxCELCountScan
	t.Cleanup(func() { maxCELCountScan = orig })

	// Exact boundary (5 <= 5) returns the exact count.
	maxCELCountScan = 5
	cnt, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID: accountID, WorkspaceID: envID,
			TimeField: enums.TraceRunTimeQueuedAt,
			From:      base.Add(-time.Minute), Until: base.Add(time.Minute),
			CEL: `!(event.data.n != 1)`,
		},
	})
	require.NoError(t, err)
	require.Equal(t, 5, cnt)

	// Exceeding the scan cap returns ErrCELScanLimitExceeded instead of silently understating count.
	maxCELCountScan = 3
	_, err = m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID: accountID, WorkspaceID: envID,
			TimeField: enums.TraceRunTimeQueuedAt,
			From:      base.Add(-time.Minute), Until: base.Add(time.Minute),
			CEL: `!(event.data.n != 1)`,
		},
	})
	require.ErrorIs(t, err, ErrCELScanLimitExceeded)
}

func TestGetTraceRunsCELScanLimitExceeded(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	base := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	// Insert 5 runs ordered newest->oldest: only the oldest (i=0) matches a == b.
	for i := range 5 {
		ts := base.Add(time.Duration(i) * time.Millisecond)
		ended := ts.Add(time.Millisecond)
		bVal := 2
		if i == 0 {
			bVal = 1
		}
		insertRunSpan(t, ctx, ins, runSpanSeed{
			AccountID: accountID, EnvID: envID,
			RunID: ulid.MustNew(ulid.Timestamp(ts), rand.Reader),
			Name:  tracingv3.SpanNameRun, QueuedAt: ts, EndedAt: &ended,
			Status: enums.StepStatusCompleted,
			Inputs: json.RawMessage(fmt.Sprintf(`[{"name":"cap/page","data":{"a":1,"b":%d}}]`, bVal)),
		})
	}

	orig := maxCELRunsScan
	t.Cleanup(func() { maxCELRunsScan = orig })

	opt := cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID: accountID, WorkspaceID: envID,
			TimeField: enums.TraceRunTimeQueuedAt,
			From:      base.Add(-time.Minute), Until: base.Add(time.Minute),
			CEL: `event.data.a == event.data.b`,
		},
		Items: 2,
	}

	// Cap smaller than candidate count before page fills -> explicit error (never silent empty page).
	maxCELRunsScan = 3
	_, err := m.GetTraceRuns(ctx, opt)
	require.ErrorIs(t, err, ErrCELScanLimitExceeded)

	// Cap >= candidate count -> succeeds with the 1 matching run.
	maxCELRunsScan = 5
	got, err := m.GetTraceRuns(ctx, opt)
	require.NoError(t, err)
	require.Len(t, got, 1)

	// When requested page fills within cap, succeeds even though more candidates exist beyond cap.
	maxCELRunsScan = 3
	optAll := opt
	optAll.Filter.CEL = `event.data.a != event.data.b`
	optAll.Items = 2
	got2, err := m.GetTraceRuns(ctx, optAll)
	require.NoError(t, err)
	require.Len(t, got2, 2)

	// Exact batch-boundary regression: when batchLimit divides maxCELRunsScan
	// (e.g. batch=2, cap=4, 5 candidates), totalScanned hits maxCELRunsScan on
	// batch 2 and the probe batch must enforce scanCap=0 -> ErrCELScanLimitExceeded
	// rather than disabling the cap and underflowing uint(maxCELRunsScan)-totalScanned.
	origBatchOverride := celCandidateBatchOverride
	t.Cleanup(func() { celCandidateBatchOverride = origBatchOverride })
	celCandidateBatchOverride = 2
	optBoundary := opt
	optBoundary.Items = 1 // batch=2 divides cap=4 evenly across 2 batches.
	optBoundary.Filter.CEL = `event.data.a == event.data.b`
	maxCELRunsScan = 4
	_, err = m.GetTraceRuns(ctx, optBoundary)
	require.ErrorIs(t, err, ErrCELScanLimitExceeded)

	// Exact match at boundary (cap == total candidates == 5, batch=2 then probe):
	// must NOT falsely error when no candidate exists beyond cap.
	maxCELRunsScan = 5
	gotExact, err := m.GetTraceRuns(ctx, optBoundary)
	require.NoError(t, err)
	require.Len(t, gotExact, 1)
}

func TestSingleRecordDirectIDTenantIsolation(t *testing.T) {
	acctA, envA := uuid.New(), uuid.New()
	acctB, envB := uuid.New(), uuid.New()
	appID, fnID := uuid.New(), uuid.New()
	mA, ins := newTestManager(t, nil, acctA, envA)
	mB, _ := newTestManager(t, nil, acctB, envB)
	mNil, _ := newTestManager(t, nil, uuid.Nil, uuid.Nil)
	ctx := t.Context()

	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	ended := now.Add(10 * time.Millisecond)
	evtID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	childRunID := ulid.MustNew(ulid.Timestamp(now.Add(time.Millisecond)), rand.Reader)
	deferEvtID := ulid.MustNew(ulid.Timestamp(now.Add(time.Millisecond)), rand.Reader)

	// Seed event, run, step span, metadata, and defer belonging exclusively to Tenant B.
	require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{{
		AccountID: acctB, EnvID: envB, InternalID: evtID,
		ReceivedAt: now, Source: "test", EventID: "ext-b", EventName: "tenant-b/evt",
		EventData: json.RawMessage(`{"secret":"b"}`), EventTS: now,
	}}))
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: acctB, EnvID: envB, AppID: appID, FunctionID: fnID,
		RunID: runID, SpanID: "root-b", Name: tracingv3.SpanNameRunQueued,
		QueuedAt: now, Status: enums.StepStatusQueued, EventIDs: []string{evtID.String()},
	})
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: acctB, EnvID: envB, AppID: appID, FunctionID: fnID,
		RunID: runID, SpanID: "fin-b", Name: tracingv3.SpanNameRun,
		QueuedAt: now, StartedAt: &now, EndedAt: &ended, Status: enums.StepStatusCompleted,
		EventIDs: []string{evtID.String()},
	})
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: acctB, EnvID: envB, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "trace-b", SpanID: "step-b",
			ParentSpanID: "fin-b", Name: meta.SpanNameStep, StartTime: now, EndTime: ended,
			Attributes: json.RawMessage(fmt.Sprintf(`{%q:"step-1"}`, meta.Attrs.StepID.Key())),
			Output:     json.RawMessage(`{"secret":"step-b"}`),
		},
		{
			AccountID: acctB, EnvID: envB, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "trace-b", SpanID: "defer-b",
			ParentSpanID: "fin-b", Name: meta.SpanNameDefer, StartTime: now, EndTime: now,
			Attributes: json.RawMessage(fmt.Sprintf(`{%q:"h1",%q:"u1",%q:"child-fn",%q:"Scheduled",%q:%q}`,
				meta.Attrs.DeferHashedID.Key(), meta.Attrs.DeferUserlandID.Key(),
				meta.Attrs.DeferFnSlug.Key(), meta.Attrs.DeferStatus.Key(),
				meta.Attrs.DeferEventID.Key(), deferEvtID.String())),
		},
		{
			AccountID: acctB, EnvID: envB, AppID: appID, FunctionID: fnID,
			RunID: childRunID, RunQueuedAt: now.Add(time.Millisecond), TraceID: "trace-child-b", SpanID: "child-q-b",
			Name: tracingv3.SpanNameRunQueued, StartTime: now, EndTime: now,
			Attributes: json.RawMessage(fmt.Sprintf(`{%q:[%q],%q:"parent-fn",%q:%q}`,
				meta.Attrs.EventIDs.Key(), deferEvtID.String(),
				meta.Attrs.DeferParentFnSlug.Key(), meta.Attrs.DeferParentRunIDs.Key(),
				fmt.Sprintf(`[%q]`, runID.String()))),
		},
	}))

	// Tenant B can read all of its own records.
	gotEvt, err := mB.GetEventByInternalID(ctx, evtID)
	require.NoError(t, err)
	require.Equal(t, evtID, gotEvt.ID)
	gotRun, err := mB.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: runID})
	require.NoError(t, err)
	require.Equal(t, runID.String(), gotRun.RunID)
	gotByTrig, err := mB.GetTraceRunsByTriggerID(ctx, evtID)
	require.NoError(t, err)
	require.Len(t, gotByTrig, 1)
	gotRoot, err := mB.GetSpansByRunID(ctx, runID)
	require.NoError(t, err)
	require.NotNil(t, gotRoot)
	gotOut, err := mB.GetSpanOutput(ctx, cqrs.SpanIdentifier{RunID: runID.String(), SpanID: "step-b"})
	require.NoError(t, err)
	require.JSONEq(t, `{"secret":"step-b"}`, string(gotOut.Data))
	gotStep, err := mB.GetStepSpanByStepID(ctx, runID, "step-1", uuid.Nil, uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "step-b", gotStep.SpanID)
	gotDefers, err := mB.GetRunDefers(ctx, []ulid.ULID{runID})
	require.NoError(t, err)
	require.Len(t, gotDefers[runID], 1)
	gotFrom, err := mB.GetRunDeferredFrom(ctx, []ulid.ULID{childRunID})
	require.NoError(t, err)
	require.Len(t, gotFrom[childRunID], 1)

	// Tenant A CANNOT read ANY of Tenant B's records by direct ID (with or without explicit tenant args).
	_, err = mA.GetEventByInternalID(ctx, evtID)
	require.ErrorIs(t, err, sql.ErrNoRows)
	evtsA, err := mA.GetEventsByInternalIDs(ctx, []ulid.ULID{evtID})
	require.NoError(t, err)
	require.Empty(t, evtsA)
	evtsExprA, err := mA.GetEventsByExpressions(ctx, []string{`event.name == "tenant-b/evt"`})
	require.NoError(t, err)
	require.Empty(t, evtsExprA)
	_, err = mA.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: runID})
	require.Error(t, err)
	_, err = mA.GetTraceRun(ctx, cqrs.TraceRunIdentifier{AccountID: acctB, WorkspaceID: envB, RunID: runID})
	require.Error(t, err)
	byTrigA, err := mA.GetTraceRunsByTriggerID(ctx, evtID)
	require.NoError(t, err)
	require.Empty(t, byTrigA)
	_, err = mA.GetSpansByRunID(ctx, runID)
	require.Error(t, err)
	outA, err := mA.GetSpanOutput(ctx, cqrs.SpanIdentifier{RunID: runID.String(), SpanID: "step-b"})
	require.NoError(t, err)
	require.Empty(t, outA.Data)
	_, err = mA.GetStepSpanByStepID(ctx, runID, "step-1", uuid.Nil, uuid.Nil)
	require.ErrorIs(t, err, sql.ErrNoRows)
	_, err = mA.GetStepSpanByStepID(ctx, runID, "step-1", acctB, envB)
	require.ErrorIs(t, err, sql.ErrNoRows)
	defersA, err := mA.GetRunDefers(ctx, []ulid.ULID{runID})
	require.NoError(t, err)
	require.Empty(t, defersA)
	fromA, err := mA.GetRunDeferredFrom(ctx, []ulid.ULID{childRunID})
	require.NoError(t, err)
	require.Empty(t, fromA)

	// Unscoped (uuid.Nil) manager fails closed on every read.
	_, err = mNil.GetEventByInternalID(ctx, evtID)
	require.ErrorIs(t, err, ErrTenantScopeRequired)
	_, err = mNil.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: runID})
	require.ErrorIs(t, err, ErrTenantScopeRequired)
	_, err = mNil.GetSpansByRunID(ctx, runID)
	require.ErrorIs(t, err, ErrTenantScopeRequired)
}

func TestGetRunsSkippedAndInvalidCEL(t *testing.T) {
	appID, fnID := uuid.New(), uuid.New()
	fake := &fakeManager{
		apps: map[string]*cqrs.App{
			"skip-app": {ID: appID, Name: "skip-app"},
		},
		functions: []*cqrs.Function{
			{ID: fnID, Slug: "skip-fn"},
		},
	}
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, fake, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	ended := now.Add(10 * time.Millisecond)

	skippedRunID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	completedRunID := ulid.MustNew(ulid.Timestamp(now.Add(time.Millisecond)), rand.Reader)

	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		AppName: "skip-app", FunctionSlug: "skip-fn",
		RunID: skippedRunID, Name: tracingv3.SpanNameRun,
		QueuedAt: now, EndedAt: &ended, Status: enums.StepStatusSkipped,
	})
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		AppName: "skip-app", FunctionSlug: "skip-fn",
		RunID: completedRunID, Name: tracingv3.SpanNameRun,
		QueuedAt: now.Add(time.Millisecond), EndedAt: &ended, Status: enums.StepStatusCompleted,
	})

	baseFilter := cqrs.GetTraceRunFilter{
		AccountID: accountID, WorkspaceID: envID,
		AppName:      []string{"skip-app"},
		FunctionSlug: []string{"skip-fn"},
		TimeField:    enums.TraceRunTimeQueuedAt,
		From:         now.Add(-time.Minute), Until: now.Add(time.Minute),
	}

	// GetRuns delegates to ClickHouse and supports RunStatusSkipped.
	fSkip := baseFilter
	fSkip.Status = []enums.RunStatus{enums.RunStatusSkipped}
	got, err := m.GetRuns(ctx, cqrs.GetTraceRunOpt{Filter: fSkip, Items: 20})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, skippedRunID.String(), got[0].RunID)
	require.Equal(t, enums.RunStatusSkipped, got[0].Status)

	cnt, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: fSkip})
	require.NoError(t, err)
	require.Equal(t, 1, cnt)

	// Invalid CEL errors must wrap cqrs.ErrInvalidRunExpression for REST v2.
	fBadCEL := baseFilter
	fBadCEL.CEL = "event.data.foo =="
	_, err = m.GetRuns(ctx, cqrs.GetTraceRunOpt{Filter: fBadCEL, Items: 20})
	require.Error(t, err)
	require.ErrorIs(t, err, cqrs.ErrInvalidRunExpression)
}

func TestGetTraceRunsOrderSkipAndBatchCronDetails(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	base := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Millisecond)

	batchID := ulid.MustNew(ulid.Timestamp(base), rand.Reader)
	const cronExpr = "*/5 * * * *"

	// Three completed runs with deliberately inverted queued_at vs ended_at,
	// plus two runs sharing ended_at to verify multi-column secondary ordering,
	// plus one skipped run.
	runA := ulid.MustNew(ulid.Timestamp(base), rand.Reader)
	runB := ulid.MustNew(ulid.Timestamp(base.Add(1*time.Second)), rand.Reader)
	runC := ulid.MustNew(ulid.Timestamp(base.Add(2*time.Second)), rand.Reader)
	runSkipped := ulid.MustNew(ulid.Timestamp(base.Add(3*time.Second)), rand.Reader)

	endEarly := base.Add(10 * time.Second)
	endLate := base.Add(30 * time.Second)

	// runA: queued earliest, ended latest, batched.
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: runA, Name: tracingv3.SpanNameRun,
		QueuedAt: base, StartedAt: &base, EndedAt: &endLate,
		Status: enums.StepStatusCompleted,
		ExtraAttrs: map[string]any{
			meta.Attrs.BatchID.Key(): batchID.String(),
		},
	})
	// runB: queued middle, ended early, cron.
	qB := base.Add(1 * time.Second)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: runB, Name: tracingv3.SpanNameRun,
		QueuedAt: qB, StartedAt: &qB, EndedAt: &endEarly,
		Status: enums.StepStatusCompleted,
		ExtraAttrs: map[string]any{
			meta.Attrs.CronSchedule.Key(): cronExpr,
		},
	})
	// runC: queued latest, ended early (same ended_at as runB -> secondary queued_at DESC puts runC before runB).
	qC := base.Add(2 * time.Second)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: runC, Name: tracingv3.SpanNameRun,
		QueuedAt: qC, StartedAt: &qC, EndedAt: &endEarly,
		Status: enums.StepStatusCompleted,
	})
	// runSkipped: skipped run.
	qS := base.Add(3 * time.Second)
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: runSkipped, Name: tracingv3.SpanNameRun,
		QueuedAt: qS, StartedAt: &qS, EndedAt: &endLate,
		Status: enums.StepStatusSkipped,
	})

	filter := cqrs.GetTraceRunFilter{
		AccountID: accountID, WorkspaceID: envID,
		TimeField: enums.TraceRunTimeQueuedAt,
		From:      base.Add(-time.Minute), Until: base.Add(time.Minute),
	}

	// 1. Default unfiltered list & count exclude skipped runs.
	gotDefault, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: filter, Items: 20})
	require.NoError(t, err)
	require.Len(t, gotDefault, 3)
	for _, r := range gotDefault {
		require.NotEqual(t, runSkipped.String(), r.RunID)
	}
	cntDefault, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: filter})
	require.NoError(t, err)
	require.Equal(t, 3, cntDefault)

	// 2. IncludeSkipped=true exposes skipped runs in both list and count.
	gotWithSkipped, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: filter, Items: 20, IncludeSkipped: true})
	require.NoError(t, err)
	require.Len(t, gotWithSkipped, 4)
	cntWithSkipped, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: filter, IncludeSkipped: true})
	require.NoError(t, err)
	require.Equal(t, 4, cntWithSkipped)

	// 3. Explicit Status=[RunStatusSkipped] returns and counts skipped runs even when IncludeSkipped=false.
	skippedFilter := filter
	skippedFilter.Status = []enums.RunStatus{enums.RunStatusSkipped}
	gotOnlySkipped, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{Filter: skippedFilter, Items: 20})
	require.NoError(t, err)
	require.Len(t, gotOnlySkipped, 1)
	require.Equal(t, runSkipped.String(), gotOnlySkipped[0].RunID)
	cntOnlySkipped, err := m.GetTraceRunsCount(ctx, cqrs.GetTraceRunOpt{Filter: skippedFilter})
	require.NoError(t, err)
	require.Equal(t, 1, cntOnlySkipped)

	// 4. Filter by queued_at while sorting by (ended_at ASC, queued_at DESC) + cursor pagination.
	order := []cqrs.GetTraceRunOrder{
		{Field: enums.TraceRunTimeEndedAt, Direction: enums.TraceRunOrderAsc},
		{Field: enums.TraceRunTimeQueuedAt, Direction: enums.TraceRunOrderDesc},
	}
	var pagedIDs []string
	cursor := ""
	for range 5 {
		page, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{
			Filter: filter,
			Order:  order,
			Cursor: cursor,
			Items:  1,
		})
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		pagedIDs = append(pagedIDs, page[0].RunID)
		cursor = page[0].Cursor
	}
	require.Equal(t, []string{runC.String(), runB.String(), runA.String()}, pagedIDs)

	// 5. BatchID, IsBatch, and CronSchedule are preserved on GetTraceRun and GetTraceRuns.
	gotA, err := m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: runA})
	require.NoError(t, err)
	require.True(t, gotA.IsBatch)
	require.NotNil(t, gotA.BatchID)
	require.Equal(t, batchID, *gotA.BatchID)
	require.Nil(t, gotA.CronSchedule)

	gotB, err := m.GetTraceRun(ctx, cqrs.TraceRunIdentifier{RunID: runB})
	require.NoError(t, err)
	require.False(t, gotB.IsBatch)
	require.Nil(t, gotB.BatchID)
	require.NotNil(t, gotB.CronSchedule)
	require.Equal(t, cronExpr, *gotB.CronSchedule)
}
