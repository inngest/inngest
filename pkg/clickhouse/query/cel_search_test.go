package query

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/run"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func goEventMatches(t *testing.T, cel string, evt event.Event) bool {
	t.Helper()
	h, err := run.NewExpressionHandler(t.Context(), run.WithExpressionHandlerExpressions([]string{cel}))
	require.NoError(t, err)
	ok, err := h.MatchEventExpressions(t.Context(), evt)
	require.NoError(t, err)
	return ok
}

type celTestRun struct {
	inputs string
	output *string
}

func TestGetTraceRunsCELMatchesExpressionSemantics(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	runs := []celTestRun{
		1: {`[{"name":"x","data":{"a":1,"b":2}}]`, new(`{"data":{"ok":true}}`)},
		2: {`[{"name":"x","data":{"a":1,"b":3}}]`, new(`{"data":{"ok":false}}`)},
		3: {`[{"name":"y","data":{"a":"1","b":2}}]`, new(`{"data":"x"}`)},
		4: {`[{"name":"y","data":{"a":true,"c":"true"}}]`, new(`{"data":{}}`)},
		5: {`[{"name":"z","data":{"a":-1,"a-b":"x","s":"xyz","list":[1,2]}}]`, new(`{"error":{"message":"boom"}}`)},
		// A batch: neither event alone has a == 1 && name == "x".
		6: {`[{"name":"x","data":{"a":2}},{"name":"y","data":{"a":1}}]`, new(`{"data":{"ok":true}}`)},
		// A cron run, with no triggering event.
		7: {`[]`, new(`{"data":{"ok":true}}`)},
		// Finished run with no output.
		8: {`[{"name":"xa","data":{"a":1,"b":1}}]`, nil},
	}

	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	runIDs := make([]ulid.ULID, len(runs))
	for i := 1; i < len(runs); i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		runIDs[i] = ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
		ended := ts.Add(10 * time.Millisecond)
		insertRunSpan(t, ctx, ins, runSpanSeed{
			AccountID: accountID, EnvID: envID, RunID: runIDs[i],
			Name: tracingv3.SpanNameRun, QueuedAt: ts, EndedAt: &ended,
			Status: enums.StepStatusCompleted,
			Inputs: json.RawMessage(runs[i].inputs),
			OutputEnvelope: runs[i].output,
		})
	}

	tests := []struct {
		cel  string
		want []int
	}{
		{`!(event.data.a == 1 && event.data.b == 2)`, []int{2, 3, 4, 5, 6, 8}},
		{`!(event.data.a == "x" || event.data.b == 2)`, []int{2, 4, 5, 6, 8}},
		{`event.data.a == event.data.b`, []int{8}},
		{`event.data.a == b"x"`, []int{}},
		{`event.v == null && event.data.a == -1`, []int{5}},
		{`event.v == null && event.data.a in [1, 2]`, []int{1, 2, 6, 8}},
		{`event.v == null && event.data["a-b"] == "x"`, []int{5}},
		{`event.v == null && event.name.startsWith("x")`, []int{1, 2, 6, 8}},
		{`event.v == null && event.data.s.contains("y")`, []int{5}},
		{`event.v == null && size(event.data.list) > 1`, []int{5}},
		{`event.foo == 2`, []int{}},
		{`event.data.a == 1 || event.foo == 2`, []int{1, 2, 6, 8}},
		// Type confusion: "1" isn't 1 and "true" isn't true.
		{`event.data.a == 1`, []int{1, 2, 6, 8}},
		{`event.data.a == true`, []int{4}},
		{`event.data.c == true`, []int{}},
		{`event.data.a != 1`, []int{3, 4, 5, 6}},
		{`event.data.b == null`, []int{4, 5, 6}},
		{`event.name == "x" && event.data.a == 1`, []int{1, 2}},
		{`output.ok == true`, []int{1, 6, 7}},
		{`output.ok != true`, []int{2, 3, 4, 5}},
		{`error.message == "boom"`, []int{5}},
		{`output == "x" || output.ok == false`, []int{2}},
		{`event.name == "x" && output.ok == true`, []int{}},
		{`event.name == "x" || output.ok == true`, []int{1, 6}},
		{`event.name == "xa" || output.ok == true`, []int{}},
		{`event.name == "z" || output.ok == true`, []int{}},
		{`event.name == "z" || error.message == "boom"`, []int{5}},
	}

	for _, test := range tests {
		t.Run(test.cel, func(t *testing.T) {
			opt := cqrs.GetTraceRunOpt{
				Filter: cqrs.GetTraceRunFilter{
					AccountID: accountID, WorkspaceID: envID,
					TimeField: enums.TraceRunTimeQueuedAt,
					From:      base.Add(-time.Minute), Until: base.Add(time.Hour),
					CEL: test.cel,
				},
				Order: []cqrs.GetTraceRunOrder{{Field: enums.TraceRunTimeQueuedAt, Direction: enums.TraceRunOrderAsc}},
				Items: 40,
			}
			got, err := m.GetTraceRuns(ctx, opt)
			require.NoError(t, err)
			ids := []string{}
			for _, r := range got {
				ids = append(ids, r.RunID)
			}
			want := []string{}
			for _, i := range test.want {
				want = append(want, runIDs[i].String())
			}
			require.Equal(t, want, ids)

			count, err := m.GetTraceRunsCount(ctx, opt)
			require.NoError(t, err)
			require.Equal(t, len(test.want), count)
		})
	}
}

func TestGetTraceRunsCELMissingEventFields(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	inputs := []string{
		1: `[{"name":"a","data":{}}]`,
		2: `[{"name":"a","id":"id-2","v":"1","ts":5,"data":{}}]`,
		3: `[{"id":"id-3","v":"","ts":null}]`,
		4: `[{"name":"b","v":null,"data":null}]`,
	}
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	runIDs := make([]ulid.ULID, len(inputs))
	for i := 1; i < len(inputs); i++ {
		ts := base.Add(time.Duration(i) * time.Second)
		runIDs[i] = ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
		ended := ts.Add(10 * time.Millisecond)
		insertRunSpan(t, ctx, ins, runSpanSeed{
			AccountID: accountID, EnvID: envID, RunID: runIDs[i],
			Name: tracingv3.SpanNameRun, QueuedAt: ts, EndedAt: &ended,
			Status: enums.StepStatusCompleted,
			Inputs: json.RawMessage(inputs[i]),
		})
	}

	tests := []struct {
		cel  string
		want []int
	}{
		{`event.v != ""`, []int{1, 2, 3, 4}},
		{`event.v != "1"`, []int{1, 3, 4}},
		{`event.v == "1"`, []int{2}},
		{`event.v == null`, []int{1, 3, 4}},
		{`event.v != null`, []int{2}},
		{`event.id == ""`, []int{1, 4}},
		{`event.id != "id-2"`, []int{1, 3, 4}},
		{`event.name == ""`, []int{3}},
		{`event.name != "a"`, []int{3, 4}},
		{`event.ts == 0`, []int{1, 3, 4}},
		{`event.ts < 10`, []int{1, 2, 3, 4}},
		{`event.data != null`, []int{1, 2, 3, 4}},
		{`event.data == null`, []int{}},
		{`event.data.a == null`, []int{1, 2, 3, 4}},
	}
	for _, test := range tests {
		t.Run(test.cel, func(t *testing.T) {
			wantSet := map[int]bool{}
			for _, i := range test.want {
				wantSet[i] = true
			}
			for i := 1; i < len(inputs); i++ {
				var evts []event.Event
				require.NoError(t, json.Unmarshal([]byte(inputs[i]), &evts))
				require.Equal(t, wantSet[i], goEventMatches(t, test.cel, evts[0]), "run %d", i)
			}

			opt := cqrs.GetTraceRunOpt{
				Filter: cqrs.GetTraceRunFilter{
					AccountID: accountID, WorkspaceID: envID,
					TimeField: enums.TraceRunTimeQueuedAt,
					From:      base.Add(-time.Minute), Until: base.Add(time.Hour),
					CEL: test.cel,
				},
				Order: []cqrs.GetTraceRunOrder{{Field: enums.TraceRunTimeQueuedAt, Direction: enums.TraceRunOrderAsc}},
				Items: 10,
			}
			got, err := m.GetTraceRuns(ctx, opt)
			require.NoError(t, err)
			ids := []string{}
			for _, r := range got {
				ids = append(ids, r.RunID)
			}
			want := []string{}
			for _, i := range test.want {
				want = append(want, runIDs[i].String())
			}
			require.Equal(t, want, ids)
		})
	}
}

func TestGetTraceRunsCELIncludesOpenRunsForEventFilter(t *testing.T) {
	accountID, envID := uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	openRunID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, RunID: openRunID,
		Name: tracingv3.SpanNameRunQueued, QueuedAt: now,
		Status: enums.StepStatusQueued,
		Inputs: json.RawMessage(`[{"name":"order/created","data":{"tier":"pro"}}]`),
	})

	// Matches event.* CEL filter
	got, err := m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID: accountID, WorkspaceID: envID,
			TimeField: enums.TraceRunTimeQueuedAt,
			From:      now.Add(-time.Minute), Until: now.Add(time.Minute),
			CEL: `event.data.tier == "pro"`,
		},
		Items: 10,
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, openRunID.String(), got[0].RunID)

	// Does not match output.* CEL filter (open runs have no output)
	got, err = m.GetTraceRuns(ctx, cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID: accountID, WorkspaceID: envID,
			TimeField: enums.TraceRunTimeQueuedAt,
			From:      now.Add(-time.Minute), Until: now.Add(time.Minute),
			CEL: `output.ok != true`,
		},
		Items: 10,
	})
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestGetTraceRunsCELPagesPastNonMatchingCandidates(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	const total = 3 * celMinCandidateBatch

	spans := make([]tracingv3.Span, total)
	runIDs := make([]string, total)
	for i := range total {
		ts := base.Add(time.Duration(i/2) * time.Millisecond)
		rid := ulid.MustNew(ulid.Timestamp(ts), rand.Reader)
		runIDs[i] = rid.String()
		attrs, err := json.Marshal(map[string]any{
			"_inngest.dynamic.status": enums.StepStatusCompleted.String(),
			"_inngest.ended_at":       fmt.Sprintf("%d", ts.Add(time.Millisecond).UnixMilli()),
		})
		require.NoError(t, err)
		spans[i] = tracingv3.Span{
			AccountID:    accountID,
			EnvID:        envID,
			RunID:        rid,
			RunQueuedAt:  ts,
			AppID:        appID,
			AppName:      "test-app",
			FunctionID:   fnID,
			FunctionSlug: "test-fn",
			TraceID:      fmt.Sprintf("trace-%04d", i),
			SpanID:       fmt.Sprintf("span-%04d", i),
			Name:         tracingv3.SpanNameRun,
			StartTime:    ts,
			EndTime:      ts.Add(time.Millisecond),
			Attributes:   attrs,
			Input:        json.RawMessage(fmt.Sprintf(`[{"name":"x","data":{"a":%d}}]`, i%100)),
		}
	}
	require.NoError(t, ins.InsertSpans(ctx, spans))

	// Negated logic leaves SQL unconstrained so pagination must skip batches of non-matches.
	cel := `!(event.data.a != 0 || event.name != "x")`
	wantSet := map[string]bool{}
	for i := range total {
		if i%100 == 0 {
			wantSet[runIDs[i]] = true
		}
	}

	opt := cqrs.GetTraceRunOpt{
		Filter: cqrs.GetTraceRunFilter{
			AccountID: accountID, WorkspaceID: envID,
			TimeField: enums.TraceRunTimeQueuedAt,
			From:      base.Add(-time.Minute), Until: base.Add(time.Hour),
			CEL: cel,
		},
		Items: 4,
	}
	gotSet := map[string]bool{}
	gotCount := 0
	for page := 0; page < 10; page++ {
		res, err := m.GetTraceRuns(ctx, opt)
		require.NoError(t, err)
		for _, r := range res {
			require.False(t, gotSet[r.RunID], "duplicate run %s across pages", r.RunID)
			gotSet[r.RunID] = true
			gotCount++
		}
		if uint(len(res)) < opt.Items {
			break
		}
		require.Len(t, res, int(opt.Items))
		opt.Cursor = res[len(res)-1].Cursor
	}
	require.Equal(t, len(wantSet), gotCount)
	require.Equal(t, wantSet, gotSet)

	count, err := m.GetTraceRunsCount(ctx, opt)
	require.NoError(t, err)
	require.Equal(t, len(wantSet), count)
}
