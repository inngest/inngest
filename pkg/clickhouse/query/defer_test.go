package query

import (
	"crypto/rand"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/inngest/inngest/pkg/tracing/meta"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func deferAttrsJSON(t *testing.T, fields map[string]any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(fields)
	require.NoError(t, err)
	return b
}

func TestGetRunDefersSingleAfterRun(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	attrs := deferAttrsJSON(t, map[string]any{
		meta.Attrs.DeferHashedID.Key():   "hash-1",
		meta.Attrs.DeferUserlandID.Key(): "user-1",
		meta.Attrs.DeferFnSlug.Key():     "deferred-fn",
		meta.Attrs.DeferStatus.Key():     enums.DeferStatusAfterRun.String(),
	})
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "span-1",
		Name: meta.SpanNameDefer, StartTime: now, EndTime: now, Attributes: attrs,
	}}))

	out, err := m.GetRunDefers(ctx, []ulid.ULID{runID})
	require.NoError(t, err)
	require.Len(t, out[runID], 1)

	d := out[runID][0]
	require.Equal(t, "hash-1", d.HashedDeferID)
	require.Equal(t, "user-1", d.UserlandDeferID)
	require.Equal(t, "deferred-fn", d.FnSlug)
	require.Equal(t, enums.DeferStatusAfterRun, d.Status)
	require.Nil(t, d.RunID)
}

func TestGetRunDefersMergesAbortOverAfterRun(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	addAttrs := deferAttrsJSON(t, map[string]any{
		meta.Attrs.DeferHashedID.Key():   "hash-2",
		meta.Attrs.DeferUserlandID.Key(): "user-2",
		meta.Attrs.DeferFnSlug.Key():     "deferred-fn",
		meta.Attrs.DeferStatus.Key():     enums.DeferStatusAfterRun.String(),
	})
	abortAttrs := deferAttrsJSON(t, map[string]any{
		meta.Attrs.DeferHashedID.Key(): "hash-2",
		meta.Attrs.DeferStatus.Key():   enums.DeferStatusAborted.String(),
	})
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "span-2-add",
			Name: meta.SpanNameDefer, StartTime: now, EndTime: now, Attributes: addAttrs,
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "span-2-abort",
			Name: meta.SpanNameDefer, StartTime: now.Add(time.Second), EndTime: now.Add(time.Second), Attributes: abortAttrs,
		},
	}))

	out, err := m.GetRunDefers(ctx, []ulid.ULID{runID})
	require.NoError(t, err)
	require.Len(t, out[runID], 1)

	d := out[runID][0]
	require.Equal(t, "hash-2", d.HashedDeferID)
	require.Equal(t, enums.DeferStatusAborted, d.Status)
	require.Equal(t, "user-2", d.UserlandDeferID)
	require.Equal(t, "deferred-fn", d.FnSlug)
}

func TestGetRunDefersResolvesChildRunIDViaEventRunsLookup(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	childRunID := ulid.MustNew(ulid.Timestamp(now.Add(10*time.Millisecond)), rand.Reader)
	hashedID := "hash-3"
	dynamicSpanID := tracing.DeferSpanRef(runID, hashedID).DynamicSpanID

	eventID, err := event.DeferEventID(runID, hashedID)
	require.NoError(t, err)

	addAttrs := deferAttrsJSON(t, map[string]any{
		meta.Attrs.DynamicSpanID.Key():   dynamicSpanID,
		meta.Attrs.DeferHashedID.Key():   hashedID,
		meta.Attrs.DeferUserlandID.Key(): "user-3",
		meta.Attrs.DeferFnSlug.Key():     "deferred-fn",
		meta.Attrs.DeferStatus.Key():     enums.DeferStatusAfterRun.String(),
		meta.Attrs.DeferEventID.Key():    eventID.String(),
	})
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: runID, RunQueuedAt: now, TraceID: "t", SpanID: "span-3",
		Name: meta.SpanNameDefer, StartTime: now, EndTime: now, Attributes: addAttrs,
	}}))

	// Child run's executor.run.queued span populates event_runs_lookup via event_runs_lookup_mv.
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: uuid.New(),
		RunID: childRunID, Name: tracingv3.SpanNameRunQueued,
		QueuedAt: now.Add(10 * time.Millisecond), Status: enums.StepStatusQueued,
		EventIDs: []string{eventID.String()},
	})

	out, err := m.GetRunDefers(ctx, []ulid.ULID{runID})
	require.NoError(t, err)
	require.Len(t, out[runID], 1)

	d := out[runID][0]
	require.Equal(t, hashedID, d.HashedDeferID)
	require.Equal(t, enums.DeferStatusAfterRun, d.Status)
	require.NotNil(t, d.RunID)
	require.Equal(t, childRunID, *d.RunID)
	require.Equal(t, "user-3", d.UserlandDeferID)
}

func TestGetRunDefersResolvesChildRunIDWhenInternalEventIDDiffers(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	// Parent run started 8 days earlier (different ISO week partition from the
	// internal ULID generated when the parent run later finalized).
	parentTime := time.Now().UTC().Add(-8 * 24 * time.Hour).Truncate(time.Millisecond)
	childTime := time.Now().UTC().Truncate(time.Millisecond)
	runID := ulid.MustNew(ulid.Timestamp(parentTime), rand.Reader)
	internalEventID := ulid.MustNew(ulid.Timestamp(childTime), rand.Reader)
	childRunID := ulid.MustNew(ulid.Timestamp(childTime.Add(10*time.Millisecond)), rand.Reader)
	hashedID := "hash-distinct-internal"
	dynamicSpanID := tracing.DeferSpanRef(runID, hashedID).DynamicSpanID

	publicEventID, err := event.DeferEventID(runID, hashedID)
	require.NoError(t, err)
	require.NotEqual(t, publicEventID, internalEventID)

	addAttrs := deferAttrsJSON(t, map[string]any{
		meta.Attrs.DynamicSpanID.Key():   dynamicSpanID,
		meta.Attrs.DeferHashedID.Key():   hashedID,
		meta.Attrs.DeferUserlandID.Key(): "user-distinct",
		meta.Attrs.DeferFnSlug.Key():     "deferred-fn",
		meta.Attrs.DeferStatus.Key():     enums.DeferStatusAfterRun.String(),
		meta.Attrs.DeferEventID.Key():    publicEventID.String(),
	})
	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
		RunID: runID, RunQueuedAt: parentTime, TraceID: "t", SpanID: "span-distinct",
		Name: meta.SpanNameDefer, StartTime: parentTime, EndTime: parentTime, Attributes: addAttrs,
	}}))

	// executor/service.go publishes inngest/deferred.schedule with EventID=publicEventID
	// and a fresh random InternalID=internalEventID.
	require.NoError(t, ins.InsertEvents(ctx, []tracingv3.Event{{
		AccountID:  accountID,
		EnvID:      envID,
		InternalID: internalEventID,
		EventID:    publicEventID.String(),
		EventName:  consts.FnDeferScheduleName,
		EventData:  json.RawMessage(`{}`),
		EventTS:    childTime,
		ReceivedAt: childTime,
	}}))

	// Child run's executor.run.queued records the internal ULID in event_ids.
	insertRunSpan(t, ctx, ins, runSpanSeed{
		AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: uuid.New(),
		RunID: childRunID, Name: tracingv3.SpanNameRunQueued,
		QueuedAt: childTime.Add(10 * time.Millisecond), Status: enums.StepStatusQueued,
		EventIDs: []string{internalEventID.String()},
	})

	out, err := m.GetRunDefers(ctx, []ulid.ULID{runID})
	require.NoError(t, err)
	require.Len(t, out[runID], 1)

	d := out[runID][0]
	require.Equal(t, hashedID, d.HashedDeferID)
	require.NotNil(t, d.RunID)
	require.Equal(t, childRunID, *d.RunID)
}

func TestGetRunDefersEmpty(t *testing.T) {
	m, _ := newTestManager(t, nil, uuid.New(), uuid.New())
	ctx := t.Context()

	out, err := m.GetRunDefers(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, out)

	out, err = m.GetRunDefers(ctx, []ulid.ULID{ulid.MustNew(ulid.Now(), rand.Reader)})
	require.NoError(t, err)
	require.Empty(t, out)
}

func TestGetRunDeferredFrom(t *testing.T) {
	accountID, envID, appID, fnID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	m, ins := newTestManager(t, nil, accountID, envID)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Millisecond)
	childRunID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	normalRunID := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	parent1 := ulid.MustNew(ulid.Timestamp(now), rand.Reader)
	parent2 := ulid.MustNew(ulid.Timestamp(now), rand.Reader)

	require.NoError(t, ins.InsertSpans(ctx, []tracingv3.Span{
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: childRunID, RunQueuedAt: now, TraceID: "t", SpanID: "child-queued",
			Name: tracingv3.SpanNameRunQueued, StartTime: now, EndTime: now,
			Attributes: deferAttrsJSON(t, map[string]any{
				meta.Attrs.DeferParentRunIDs.Key(): []string{parent1.String(), parent2.String()},
				meta.Attrs.DeferParentFnSlug.Key(): "parent-fn",
			}),
		},
		{
			AccountID: accountID, EnvID: envID, AppID: appID, FunctionID: fnID,
			RunID: normalRunID, RunQueuedAt: now, TraceID: "t", SpanID: "normal-queued",
			Name: tracingv3.SpanNameRunQueued, StartTime: now, EndTime: now,
			Attributes: json.RawMessage(`{}`),
		},
	}))

	out, err := m.GetRunDeferredFrom(ctx, []ulid.ULID{childRunID, normalRunID})
	require.NoError(t, err)
	require.Len(t, out[childRunID], 2)
	require.Equal(t, parent1, out[childRunID][0].RunID)
	require.Equal(t, "parent-fn", out[childRunID][0].FnSlug)
	require.Equal(t, parent2, out[childRunID][1].RunID)
	require.Equal(t, "parent-fn", out[childRunID][1].FnSlug)
	require.Empty(t, out[normalRunID])

	empty, err := m.GetRunDeferredFrom(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, empty)
}
