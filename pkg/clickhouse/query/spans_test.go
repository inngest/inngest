package query

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	loader "github.com/inngest/inngest/pkg/coreapi/graph/loaders"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/tracing/meta"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestGetSpansByRunIDTreeStepsExtendedTraceAndMetadata(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	stepAttrs, err := json.Marshal(map[string]any{
		meta.Attrs.StepID.Key():           "step-hash-1",
		meta.Attrs.StepUserlandID.Key():   "fetch-user",
		meta.Attrs.StepName.Key():         "fetch-user",
		meta.Attrs.StepType.Key():         enums.StepTypeRun.String(),
		meta.Attrs.DynamicStatus.Key():    enums.StepStatusCompleted.String(),
		meta.Attrs.QueuedAt.Key():         now.Add(10 * time.Millisecond).UnixMilli(),
	})
	require.NoError(t, err)

	extAttrs, err := json.Marshal(map[string]any{
		meta.Attrs.IsUserland.Key():           true,
		meta.Attrs.UserlandName.Key():         "http.get /users",
		meta.Attrs.UserlandKind.Key():         "client",
		meta.Attrs.UserlandScopeName.Key():    "my-tracer",
		meta.Attrs.UserlandScopeVersion.Key(): "1.0.0",
		meta.Attrs.UserlandServiceName.Key():  "users-svc",
		meta.Attrs.StepID.Key():               "step-hash-1",
		meta.Attrs.StepUserlandID.Key():       "fetch-user",
	})
	require.NoError(t, err)

	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, TraceID: "trace-1", SpanID: "root-span",
			Name: meta.SpanNameRun, StartTime: now, EndTime: now.Add(time.Second),
			Attributes: json.RawMessage(`{}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, TraceID: "trace-1", SpanID: "step-span", ParentSpanID: "root-span",
			Name: meta.SpanNameStep, StartTime: now.Add(10 * time.Millisecond), EndTime: now.Add(500 * time.Millisecond),
			Attributes: stepAttrs,
			Output:     json.RawMessage(`{"id":42}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, TraceID: "trace-1", SpanID: "ext-span", ParentSpanID: "step-span",
			Name: "sdk.extended_trace", StartTime: now.Add(20 * time.Millisecond), EndTime: now.Add(120 * time.Millisecond),
			Attributes: extAttrs,
		},
	}))

	// Attach run, step (including step_attempt folded with step), and extended_trace metadata.
	// Also test created_at winning, created_at tie-break by values DESC, null preservation, and user/internal separation.
	stepID := "fetch-user"
	require.NoError(t, ins.InsertRunMetadata(ctx, []tracingv3.RunMetadata{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "stale.kind", IsUser: false, Values: json.RawMessage(`{"v":1,"old":true}`), CreatedAt: now,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "stale.kind", IsUser: false, Values: json.RawMessage(`{"v":2,"gone":null}`), CreatedAt: now.Add(time.Second),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "tied", IsUser: true, Values: json.RawMessage(`{"v":1}`), CreatedAt: now,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "tied", IsUser: true, Values: json.RawMessage(`{"v":2}`), CreatedAt: now,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "shared", IsUser: true, Values: json.RawMessage(`{"user":true}`), CreatedAt: now,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "shared", IsUser: false, Values: json.RawMessage(`{"internal":true}`), CreatedAt: now,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "step-span", Scope: "step_attempt", StepID: &stepID,
			Kind: "ai", IsUser: false, Values: json.RawMessage(`{"tokens":10}`), CreatedAt: now,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "step-span", Scope: "step", StepID: &stepID,
			Kind: "ai", IsUser: false, Values: json.RawMessage(`{"tokens":25}`), CreatedAt: now.Add(5 * time.Second),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "ext-span", Scope: "extended_trace",
			Kind: "custom", IsUser: true, Values: json.RawMessage(`{"latency":100}`), CreatedAt: now,
		},
	}))

	root, err := m.GetSpansByRunID(ctx, runID)
	require.NoError(t, err)
	require.Equal(t, "root-span", root.SpanID)
	require.True(t, root.GetIsRoot())
	require.Nil(t, root.GetOutputID(), "root span without I/O must not have OutputID")
	require.Len(t, root.Metadata, 4)

	type mdKey struct {
		kind   string
		isUser bool
	}
	rootMD := map[mdKey]*cqrs.SpanMetadata{}
	for _, md := range root.Metadata {
		rootMD[mdKey{string(md.Kind), md.IsUser}] = md
	}
	require.JSONEq(t, `2`, string(rootMD[mdKey{"stale.kind", false}].Values["v"]))
	require.JSONEq(t, `null`, string(rootMD[mdKey{"stale.kind", false}].Values["gone"]))
	require.JSONEq(t, `2`, string(rootMD[mdKey{"tied", true}].Values["v"]))
	require.JSONEq(t, `true`, string(rootMD[mdKey{"shared", true}].Values["user"]))
	require.JSONEq(t, `true`, string(rootMD[mdKey{"shared", false}].Values["internal"]))

	// Step child + folded metadata (step_attempt collapsed into step)
	require.Len(t, root.Children, 1)
	step := root.Children[0]
	require.Equal(t, "step-span", step.SpanID)
	require.Equal(t, appID, step.AppID)
	require.Equal(t, fnID, step.FunctionID)
	require.NotNil(t, step.GetOutputID())
	require.Len(t, step.Metadata, 1)
	require.Equal(t, "ai", string(step.Metadata[0].Kind))
	require.JSONEq(t, `25`, string(step.Metadata[0].Values["tokens"]))

	// Round-trip OutputID through GetSpanOutput
	sid := &cqrs.SpanIdentifier{}
	require.NoError(t, sid.Decode(*step.GetOutputID()))
	require.Equal(t, runID.String(), sid.RunID)
	require.Equal(t, "step-span", sid.SpanID)
	require.NotNil(t, sid.Preview)
	require.True(t, *sid.Preview)

	so, err := m.GetSpanOutput(ctx, *sid)
	require.NoError(t, err)
	require.False(t, so.IsError)
	require.JSONEq(t, `{"id":42}`, string(so.Data))

	// Extended trace child + metadata + extracted userland attributes
	require.Len(t, step.Children, 1)
	ext := step.Children[0]
	require.Equal(t, "ext-span", ext.SpanID)
	require.NotNil(t, ext.Attributes.IsUserland)
	require.True(t, *ext.Attributes.IsUserland)
	require.NotNil(t, ext.Attributes.UserlandName)
	require.Equal(t, "http.get /users", *ext.Attributes.UserlandName)
	require.Len(t, ext.Metadata, 1)
	require.JSONEq(t, `100`, string(ext.Metadata[0].Values["latency"]))
}

func TestGetSpansByRunIDRootSelection(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)

	// Still-running function: executor.run.started wins over executor.run.queued regardless of order.
	for _, order := range [][2]string{{"queued", "started"}, {"started", "queued"}} {
		t.Run("running_"+order[0]+"_first", func(t *testing.T) {
			runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
			for _, k := range order {
				spanID, name := "run-queued", tracingv3.SpanNameRunQueued
				if k == "started" {
					spanID, name = "run-started", tracingv3.SpanNameRunStarted
				}
				require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{{
					AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
					RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: spanID,
					ParentSpanID: "unwritten-root", Name: name, StartTime: now, EndTime: now,
					Attributes: json.RawMessage(`{}`),
				}}))
			}
			root, err := m.GetSpansByRunID(ctx, runID)
			require.NoError(t, err)
			require.Equal(t, "run-started", root.SpanID)
		})
	}

	// Only queued: executor.run.queued becomes root.
	t.Run("queued_only", func(t *testing.T) {
		runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
		require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "run-queued",
			ParentSpanID: "unwritten-root", Name: tracingv3.SpanNameRunQueued, StartTime: now, EndTime: now,
			Attributes: json.RawMessage(`{}`),
		}}))
		root, err := m.GetSpansByRunID(ctx, runID)
		require.NoError(t, err)
		require.Equal(t, "run-queued", root.SpanID)
	})

	// Genuine root wins over earlier-timestamped child spans.
	t.Run("genuine_root_wins", func(t *testing.T) {
		runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
		require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
			{
				AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
				RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "run-started",
				ParentSpanID: "run-root", Name: tracingv3.SpanNameRunStarted, StartTime: now, EndTime: now.Add(time.Second),
				Attributes: json.RawMessage(`{}`),
			},
			{
				AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
				RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "run-root",
				Name: meta.SpanNameRun, StartTime: now.Add(2 * time.Second), EndTime: now.Add(3 * time.Second),
				Attributes: json.RawMessage(`{}`),
			},
		}))
		root, err := m.GetSpansByRunID(ctx, runID)
		require.NoError(t, err)
		require.Equal(t, "run-root", root.SpanID)
		require.Len(t, root.Children, 1)
		require.Equal(t, "run-started", root.Children[0].SpanID)
	})

	// No spans -> error
	_, err := m.GetSpansByRunID(ctx, ulid.MustNew(ulid.Timestamp(now), rand.Reader))
	require.Error(t, err)
}

func TestGetSpanOutputSplitColumnsAndInputSpanID(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	_, err := m.GetSpanOutput(ctx, cqrs.SpanIdentifier{})
	require.Error(t, err)
	_, err = m.GetSpanOutput(ctx, cqrs.SpanIdentifier{SpanID: "only-span"})
	require.Error(t, err)

	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "ok",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now,
			Attributes: json.RawMessage(`{}`),
			Output:     json.RawMessage(`{"data":"my-result"}`),
			Input:      json.RawMessage(`{"input":true}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "failed",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now,
			Attributes: json.RawMessage(`{}`),
			Error:      json.RawMessage(`{"name":"Error","message":"boom"}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "input-holder",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now,
			Attributes: json.RawMessage(`{}`),
			Input:      json.RawMessage(`{"prompt":"hello"}`),
		},
	}))

	out, err := m.GetSpanOutput(ctx, cqrs.SpanIdentifier{RunID: runID.String(), SpanID: "ok"})
	require.NoError(t, err)
	require.False(t, out.IsError)
	require.JSONEq(t, `{"data":"my-result"}`, string(out.Data))
	require.JSONEq(t, `{"input":true}`, string(out.Input))

	out, err = m.GetSpanOutput(ctx, cqrs.SpanIdentifier{
		RunID: runID.String(), SpanID: "failed", InputSpanID: new("input-holder"),
	})
	require.NoError(t, err)
	require.True(t, out.IsError)
	require.JSONEq(t, `{"name":"Error","message":"boom"}`, string(out.Data))
	require.JSONEq(t, `{"prompt":"hello"}`, string(out.Input))
}

func TestGetStepSpanByStepID(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	stepAttrs := func(stepID, name string, status enums.StepStatus) json.RawMessage {
		b, err := json.Marshal(map[string]any{
			meta.Attrs.StepID.Key():        stepID,
			meta.Attrs.StepName.Key():      name,
			meta.Attrs.DynamicStatus.Key(): status.String(),
		})
		require.NoError(t, err)
		return b
	}

	// Step A has both discovery and finalized executor.step -> executor.step must win.
	// Step B has only executor.step.pause_started -> pause_started is returned.
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "step-a-disc",
			Name: meta.SpanNameStepDiscovery, StartTime: now, EndTime: now.Add(time.Millisecond),
			Attributes: stepAttrs("hash-a", "step-a", enums.StepStatusQueued),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "step-a-final",
			Name: meta.SpanNameStep, StartTime: now.Add(5 * time.Millisecond), EndTime: now.Add(50 * time.Millisecond),
			Attributes: stepAttrs("hash-a", "step-a", enums.StepStatusCompleted),
			Output:     json.RawMessage(`"ok"`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "step-b-pause",
			Name: tracingv3.SpanNameStepPauseStarted, StartTime: now.Add(10 * time.Millisecond), EndTime: now.Add(10 * time.Millisecond),
			Attributes: stepAttrs("hash-b", "step-b", enums.StepStatusWaiting),
		},
	}))

	require.NoError(t, ins.InsertRunMetadata(ctx, []tracingv3.RunMetadata{{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: runID, RunQueuedAt: now, SpanID: "step-a-final", Scope: "step",
		Kind: "step.meta", IsUser: true, Values: json.RawMessage(`{"k":"v"}`), CreatedAt: now,
	}}))

	spanA, err := m.GetStepSpanByStepID(ctx, runID, "hash-a", accountID, envID)
	require.NoError(t, err)
	require.Equal(t, "step-a-final", spanA.SpanID)
	require.Equal(t, enums.StepStatusCompleted, spanA.Status)
	require.NotNil(t, spanA.GetOutputID())
	require.Len(t, spanA.Metadata, 1)
	require.JSONEq(t, `"v"`, string(spanA.Metadata[0].Values["k"]))

	spanB, err := m.GetStepSpanByStepID(ctx, runID, "hash-b", accountID, envID)
	require.NoError(t, err)
	require.Equal(t, "step-b-pause", spanB.SpanID)
	require.Equal(t, enums.StepStatusWaiting, spanB.Status)

	_, err = m.GetStepSpanByStepID(ctx, runID, "no-such-step", accountID, envID)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestRunTraceGroupsStepsBySpanPath(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	path, err := json.Marshal([]meta.SpanPathElement{{ID: "agent", Name: "Research agent", Kind: "agent"}})
	require.NoError(t, err)

	mkAttrs := func(stepID string, queued time.Time, withPath bool) json.RawMessage {
		a := map[string]any{
			meta.Attrs.StepID.Key():   stepID,
			meta.Attrs.StepName.Key(): stepID,
			meta.Attrs.QueuedAt.Key(): queued.UnixMilli(),
		}
		if withPath {
			a[meta.Attrs.StepSpanPath.Key()] = string(path)
			a[meta.Attrs.StepOrigin.Key()] = "inngest@3.44.0"
		}
		b, err := json.Marshal(a)
		require.NoError(t, err)
		return b
	}

	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "run",
			Name: meta.SpanNameRun, StartTime: now, EndTime: now.Add(time.Second),
			Attributes: json.RawMessage(`{}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "plan", ParentSpanID: "run",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now.Add(10 * time.Millisecond),
			Attributes: mkAttrs("plan", now, true),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "search", ParentSpanID: "run",
			Name: meta.SpanNameStep, StartTime: now.Add(20 * time.Millisecond), EndTime: now.Add(30 * time.Millisecond),
			Attributes: mkAttrs("search", now.Add(20*time.Millisecond), false),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "search-exec", ParentSpanID: "search",
			Name: meta.SpanNameExecution, StartTime: now.Add(20 * time.Millisecond), EndTime: now.Add(30 * time.Millisecond),
			Attributes: mkAttrs("search", now.Add(20*time.Millisecond), true),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "after", ParentSpanID: "run",
			Name: meta.SpanNameStep, StartTime: now.Add(40 * time.Millisecond), EndTime: now.Add(50 * time.Millisecond),
			Attributes: mkAttrs("after", now.Add(40*time.Millisecond), false),
		},
	}))

	root, err := m.GetSpansByRunID(ctx, runID)
	require.NoError(t, err)
	trace, err := loader.ConvertRunSpanFor(ctx, m, root)
	require.NoError(t, err)

	require.Len(t, trace.ChildrenSpans, 2)
	group := trace.ChildrenSpans[0]
	require.Equal(t, "Research agent", group.Name)
	require.Equal(t, loader.SpanGroupStepType, group.StepType)
	require.Len(t, group.ChildrenSpans, 2)
	require.Equal(t, "plan", group.ChildrenSpans[0].Name)
	require.Equal(t, "search", group.ChildrenSpans[1].Name)
	require.Equal(t, "inngest@3.44.0", *group.ChildrenSpans[1].Origin)
	require.Equal(t, "after", trace.ChildrenSpans[1].Name)
}

func TestGetSpansByRunIDSkipsMalformedMetadataAndOrdersDeterministically(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{{
		AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
		RunID: runID, RunQueuedAt: now, TraceID: "trace-meta-bad", SpanID: "root-span",
		Name: meta.SpanNameRun, StartTime: now, EndTime: now.Add(time.Second),
		Attributes: json.RawMessage(`{}`),
	}}))

	// Insert two valid metadata rows out of chronological/alphabetical order plus one malformed JSON row.
	require.NoError(t, ins.InsertRunMetadata(ctx, []tracingv3.RunMetadata{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "z.later", IsUser: true, Values: json.RawMessage(`{"ok":true}`), CreatedAt: now.Add(2 * time.Second),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "b.same_ts", IsUser: true, Values: json.RawMessage(`{"b":1}`), CreatedAt: now,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "a.same_ts", IsUser: true, Values: json.RawMessage(`{"a":1}`), CreatedAt: now,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, AppName: "app", FunctionID: fnID, FunctionSlug: "fn",
			RunID: runID, RunQueuedAt: now, SpanID: "root-span", Scope: "run",
			Kind: "bad.json", IsUser: true, Values: json.RawMessage(`{not-valid-json`), CreatedAt: now.Add(time.Second),
		},
	}))

	root, err := m.GetSpansByRunID(ctx, runID)
	require.NoError(t, err, "malformed metadata row must be skipped without failing GetSpansByRunID")
	require.Len(t, root.Metadata, 3)
	require.Equal(t, "a.same_ts", string(root.Metadata[0].Kind))
	require.Equal(t, "b.same_ts", string(root.Metadata[1].Kind))
	require.Equal(t, "z.later", string(root.Metadata[2].Kind))
}

func TestGetSpansByRunIDDeduplicatesEqualStartTimeAndClearsStaleParent(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	// Earlier revision of root-span has a bogus parent_span_id pointing to child-span
	// and an earlier end_time. Newer revision has identical start_time, later end_time,
	// and empty parent_span_id. If stale parentOf["root-span"] leaked, root-span
	// would be attached under child-span instead of becoming the root.
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-dedup", SpanID: "root-span",
			ParentSpanID: "child-span", Name: meta.SpanNameRun,
			StartTime: now, EndTime: now.Add(10 * time.Millisecond),
			Attributes: json.RawMessage(`{"_inngest.dynamic.status":"Running"}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-dedup", SpanID: "child-span",
			ParentSpanID: "root-span", Name: meta.SpanNameStep,
			StartTime: now.Add(time.Millisecond), EndTime: now.Add(5 * time.Millisecond),
			Attributes: json.RawMessage(`{}`),
		},
	}))
	time.Sleep(5 * time.Millisecond)
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-dedup", SpanID: "root-span",
			ParentSpanID: "", Name: meta.SpanNameRun,
			StartTime: now, EndTime: now.Add(50 * time.Millisecond),
			Attributes: json.RawMessage(`{"_inngest.dynamic.status":"Completed"}`),
		},
	}))

	root, err := m.GetSpansByRunID(ctx, runID)
	require.NoError(t, err)
	require.Equal(t, "root-span", root.SpanID)
	require.Equal(t, enums.StepStatusCompleted, root.Status)
	require.Empty(t, root.ParentSpanID)
	require.Len(t, root.Children, 1)
	require.Equal(t, "child-span", root.Children[0].SpanID)
}

func TestGetSpanOutputTenantScopingAndDeterministicOrder(t *testing.T) {
	acctA, envA := uuid.New(), uuid.New()
	acctB, envB := uuid.New(), uuid.New()
	mA, ins := newTestManager(t, nil, acctA, envA)
	mB, _ := newTestManager(t, nil, acctB, envB)
	ctx := t.Context()

	appID, fnID := uuid.New(), uuid.New()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	// Two tenants sharing the same (run_id, span_id) with distinct end_time and output,
	// plus a second newer row for tenant A to verify deterministic end_time DESC ordering.
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: acctA, EnvID: envA, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "shared-span",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now.Add(10 * time.Millisecond),
			Attributes: json.RawMessage(`{}`),
			Output:     json.RawMessage(`{"tenant":"A-old"}`),
		},
		{
			AccountID: acctA, EnvID: envA, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "shared-span",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now.Add(20 * time.Millisecond),
			Attributes: json.RawMessage(`{}`),
			Output:     json.RawMessage(`{"tenant":"A"}`),
		},
		{
			AccountID: acctB, EnvID: envB, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "shared-span",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now.Add(50 * time.Millisecond),
			Attributes: json.RawMessage(`{}`),
			Output:     json.RawMessage(`{"tenant":"B"}`),
		},
	}))

	// Tenant A's manager always returns tenant A's latest row, even when SpanIdentifier omits tenant IDs.
	outA, err := mA.GetSpanOutput(ctx, cqrs.SpanIdentifier{
		RunID: runID.String(), SpanID: "shared-span",
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"tenant":"A"}`, string(outA.Data))

	// Tenant B's manager returns tenant B's row strictly.
	outB, err := mB.GetSpanOutput(ctx, cqrs.SpanIdentifier{
		AccountID: acctB, WorkspaceID: envB, RunID: runID.String(), SpanID: "shared-span",
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"tenant":"B"}`, string(outB.Data))

	// Tenant A's manager refuses cross-tenant SpanIdentifier requests.
	outCross, err := mA.GetSpanOutput(ctx, cqrs.SpanIdentifier{
		AccountID: acctB, WorkspaceID: envB, RunID: runID.String(), SpanID: "shared-span",
	})
	require.NoError(t, err)
	require.Empty(t, outCross.Data)
	require.Empty(t, outCross.Input)
}

func TestGetSpansByRunIDIncludesStepsWhileRunIsInFlight(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	// While a run is still running, executor.run (span_id="future-root") has
	// not been written yet; queued/started markers and completed/waiting steps
	// all point to parent_span_id="future-root".
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-live", SpanID: "queued-span",
			ParentSpanID: "future-root", Name: tracingv3.SpanNameRunQueued,
			StartTime: now, EndTime: now, Attributes: json.RawMessage(`{"_inngest.dynamic.status":"Queued"}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-live", SpanID: "started-span",
			ParentSpanID: "future-root", Name: tracingv3.SpanNameRunStarted,
			StartTime: now.Add(5 * time.Millisecond), EndTime: now.Add(5 * time.Millisecond),
			Attributes: json.RawMessage(`{"_inngest.dynamic.status":"Running"}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-live", SpanID: "step-1",
			ParentSpanID: "future-root", Name: meta.SpanNameStep,
			StartTime: now.Add(10 * time.Millisecond), EndTime: now.Add(20 * time.Millisecond),
			Attributes: json.RawMessage(`{"_inngest.step.id":"s1","_inngest.dynamic.status":"Completed"}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-live", SpanID: "step-2",
			ParentSpanID: "future-root", Name: meta.SpanNameStep,
			StartTime: now.Add(25 * time.Millisecond), EndTime: now.Add(30 * time.Millisecond),
			Attributes: json.RawMessage(`{"_inngest.step.id":"s2","_inngest.dynamic.status":"Waiting"}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-live", SpanID: "step-2-exec",
			ParentSpanID: "step-2", Name: meta.SpanNameExecution,
			StartTime: now.Add(26 * time.Millisecond), EndTime: now.Add(29 * time.Millisecond),
			Attributes: json.RawMessage(`{}`),
		},
	}))

	root, err := m.GetSpansByRunID(ctx, runID)
	require.NoError(t, err)
	require.Equal(t, "started-span", root.SpanID)
	require.Nil(t, root.GetParentSpanID(), "fallback root must not point at missing executor.run span")
	require.True(t, root.GetIsRoot())
	require.Len(t, root.Children, 2, "sibling steps under missing root must be attached while running")
	require.Equal(t, "step-1", root.Children[0].SpanID)
	require.NotNil(t, root.Children[0].GetParentSpanID())
	require.Equal(t, "started-span", *root.Children[0].GetParentSpanID())
	require.Equal(t, "step-2", root.Children[1].SpanID)
	require.NotNil(t, root.Children[1].GetParentSpanID())
	require.Equal(t, "started-span", *root.Children[1].GetParentSpanID())
	require.Len(t, root.Children[1].Children, 1)
	require.Equal(t, "step-2-exec", root.Children[1].Children[0].SpanID)
	require.NotNil(t, root.Children[1].Children[0].GetParentSpanID())
	require.Equal(t, "step-2", *root.Children[1].Children[0].GetParentSpanID())

	gqlTrace, err := loader.ConvertRunSpanFor(ctx, m, root)
	require.NoError(t, err)
	require.True(t, gqlTrace.IsRoot)
	require.Nil(t, gqlTrace.ParentSpanID)
	require.Len(t, gqlTrace.ChildrenSpans, 2)
	for _, child := range gqlTrace.ChildrenSpans {
		require.NotNil(t, child.ParentSpanID)
		require.Equal(t, gqlTrace.SpanID, *child.ParentSpanID)
	}
}

func TestGetStepSpanByStepIDPrefersLatestRetryAttempt(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-retry", SpanID: "attempt-0",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now.Add(10 * time.Millisecond),
			Attributes: json.RawMessage(`{"_inngest.step.id":"flaky","_inngest.step.attempt":"0","_inngest.dynamic.status":"Errored"}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-retry", SpanID: "attempt-1",
			Name: meta.SpanNameStep, StartTime: now.Add(20 * time.Millisecond), EndTime: now.Add(30 * time.Millisecond),
			Attributes: json.RawMessage(`{"_inngest.step.id":"flaky","_inngest.step.attempt":"1","_inngest.dynamic.status":"Completed"}`),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t-retry", SpanID: "retrying-0",
			Name: meta.SpanNameStep, StartTime: now, EndTime: now.Add(5 * time.Millisecond),
			Attributes: json.RawMessage(`{"_inngest.step.id":"still-retrying","_inngest.step.attempt":"0","_inngest.dynamic.status":"Errored"}`),
		},
	}))

	got, err := m.GetStepSpanByStepID(ctx, runID, "flaky", accountID, envID)
	require.NoError(t, err)
	require.Equal(t, "attempt-1", got.SpanID)
	require.Equal(t, enums.StepStatusCompleted, got.Status)

	retrying, err := m.GetStepSpanByStepID(ctx, runID, "still-retrying", accountID, envID)
	require.NoError(t, err)
	require.Equal(t, "retrying-0", retrying.SpanID)
	require.Equal(t, enums.StepStatusErrored, retrying.Status)
}
