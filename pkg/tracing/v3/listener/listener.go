// Package listener implements a backend-neutral trace v3
// execution.SyncLifecycleListener and in-process batching sink.
//
// The executor and runner call its hooks synchronously, so every hook does
// nothing but build a trace v3 entity and hand it to a non-blocking Sink;
// background batcher goroutines (batch.go) drain per-entity channels and flush
// batches through a backend-specific tracingv3.Inserter (DuckDB, ClickHouse,
// etc.).
//
// run_spans (run_trace_spans) are created through this listener's own
// tracingv3.TracerProvider (see tracing.go) instead of building rows by hand.
package listener

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/headers"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/inngest/inngest/pkg/tracing/meta"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/inngest/inngest/pkg/util/interval"
	"github.com/inngest/inngestgo"
	"github.com/oklog/ulid/v2"
	"go.opentelemetry.io/otel/trace"
)

// listener implements execution.SyncLifecycleListener. Every hook body does
// nothing but build an entity and hand it to the Sink (spans via the
// listener's own TracerProvider and SpanExporter) — no I/O, no locking, no
// flush logic, since a Sink must never block — which is what makes it safe to
// call synchronously from the executor and runner.
type listener struct {
	execution.NoopSyncLifecycleListener

	sink tracingv3.Sink

	// tp backs every per-step hook's span creation (l.createSpan) — see
	// tracing.go. It exports through a SpanExporter wired to sink.
	tp tracingv3.TracerProvider

	// metaTimeMu guarantees strictly increasing microsecond timestamps per
	// (run_id, span_id) across back-to-back OnMetadataEntry calls (e.g.
	// multi-score batches writing experiment + score rows within the same
	// millisecond) without letting interleaved runs interfere.
	metaTimeMu        sync.Mutex
	lastMetaCreatedAt map[metaTimeKey]time.Time
}

type metaTimeKey struct {
	runID  ulid.ULID
	spanID string
}

const maxMetaTimeKeys = 4096

// newListenerWithSink returns a listener with no TracerProvider, so hooks
// that only create spans are no-ops. Used by tests that exercise a hook's
// own entity building in isolation.
func newListenerWithSink(sink tracingv3.Sink) *listener {
	return &listener{sink: sink}
}

func (l *listener) sendEvent(ctx context.Context, e tracingv3.Event) {
	l.sink.SendEvent(ctx, e)
}

func (l *listener) sendMetadata(ctx context.Context, m tracingv3.RunMetadata) {
	l.sink.SendRunMetadata(ctx, m)
}

// scanTriggerEvents collects the first triggering event's name and every
// triggering event's Meta.Sessions into the run-level session list, deduped
// and sorted by (Key, ID) for determinism, and capped at consts.MaxRunSessions.
// A malformed entry is skipped rather than failing the whole span.
func scanTriggerEvents(evts []json.RawMessage) (triggerEventName string, sessions meta.EventSessions) {
	for _, raw := range evts {
		var evt event.Event
		if err := json.Unmarshal(raw, &evt); err != nil {
			continue
		}
		if triggerEventName == "" && evt.Name != "" {
			triggerEventName = evt.Name
		}
		for name, id := range evt.Meta.Sessions {
			sessions = append(sessions, meta.EventSession{Key: name, ID: id})
		}
	}
	if len(sessions) == 0 {
		return triggerEventName, nil
	}

	slices.SortFunc(sessions, func(a, b meta.EventSession) int {
		if c := cmp.Compare(a.Key, b.Key); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	sessions = slices.Compact(sessions)

	if len(sessions) > consts.MaxRunSessions {
		sessions = sessions[:consts.MaxRunSessions]
	}
	return triggerEventName, sessions
}

// addRunEventAttrs sets the run-level, event-derived span attributes:
// event.ids, event.trigger.name, and event.sessions. Each is omitted
// entirely rather than set empty when not applicable (e.g. a cron-only run
// has no triggering event).
func addRunEventAttrs(attrs *meta.SerializableAttrs, md sv2.Metadata, evts []json.RawMessage) {
	if len(md.Config.EventIDs) > 0 {
		ids := make([]string, len(md.Config.EventIDs))
		for i, id := range md.Config.EventIDs {
			ids[i] = id.String()
		}
		meta.AddAttr(attrs, meta.Attrs.EventIDs, &ids)
	}
	triggerEventName, sessions := scanTriggerEvents(evts)
	if triggerEventName != "" {
		meta.AddAttr(attrs, meta.Attrs.TriggeringEventName, &triggerEventName)
	}
	if len(sessions) > 0 {
		meta.AddAttr(attrs, meta.Attrs.Sessions, &sessions)
	}
}

// addScheduledAtAttr sets the run's scheduled_at from its run state, fixed
// when the run was scheduled. State written before scheduled_at was recorded
// has none, so the attribute is left unset and readers fall back to the
// run's queued_at.
func addScheduledAtAttr(attrs *meta.SerializableAttrs, md sv2.Metadata) {
	if !md.Config.ScheduledAt.IsZero() {
		meta.AddAttr(attrs, meta.Attrs.ScheduledAt, &md.Config.ScheduledAt)
	}
}

// addEventsInputAttr sets meta.Attrs.EventsInput to evts marshaled as a
// single JSON array, so the run spans' `input` column (see spanExportRow)
// carries the triggering events. A nil evts (e.g. a cron-triggered run,
// which has no triggering event at all) is substituted with an empty slice
// first — json.Marshal(nil slice) writes the JSON literal null, not [],
// and readers of inngest.runs.inputs (NOT NULL) expect an array of "zero
// events".
func addEventsInputAttr(ctx context.Context, attrs *meta.SerializableAttrs, evts []json.RawMessage) {
	if evts == nil {
		evts = []json.RawMessage{}
	}
	// Joined by hand rather than json.Marshal'd, which would compact (and
	// re-validate) each event's bytes: the events go in as stored.
	var sb strings.Builder
	sb.WriteByte('[')
	for i, e := range evts {
		if i > 0 {
			sb.WriteByte(',')
		}
		if len(e) == 0 {
			sb.WriteString("null") // as json.Marshal writes an empty RawMessage
			continue
		}
		sb.Write(e)
	}
	sb.WriteByte(']')
	str := sb.String()
	meta.AddAttr(attrs, meta.Attrs.EventsInput, &str)

	addDeferParentAttrs(attrs, deferredScheduleMetadata(ctx, evts))
}

// createSpan is nil-safe: l.tp is nil on a *listener built via
// newListenerWithSink directly (see listener_test.go) rather than
// NewListener, and calling a method on a nil interface panics, so every hook
// must go through this rather than l.tp.CreateSpan directly.
func (l *listener) createSpan(ctx context.Context, name string, opts *tracing.CreateSpanOptions) (*meta.SpanReference, error) {
	if l.tp == nil {
		return nil, nil
	}
	if opts.Attributes == nil {
		opts.Attributes = meta.NewAttrSet()
	}
	addTenantAndDebugAttrs(opts.Attributes, opts.Metadata)
	addQueueItemAttrs(opts.Attributes, opts.QueueItem)
	ref, err := l.tp.CreateSpan(ctx, name, opts)
	if err != nil {
		logger.StdlibLogger(ctx).Error("dualwrite: failed to create span", "error", err, "name", name)
	}
	return ref, err
}

func (l *listener) OnFunctionScheduled(ctx context.Context, md sv2.Metadata, item queue.Item, evts []json.RawMessage) {
	// A point span: start and end both pinned to queuedAt. StartedAt/EndedAt
	// are explicitly set nil (rather than left for tracingv3.CreateSpan to
	// auto-populate from StartTime/EndTime) since the run has only been
	// queued, not started or ended.
	queuedAt := ulid.Time(md.ID.RunID.Time())
	attrs := meta.NewAttrSet()
	meta.AddAttr(attrs, meta.Attrs.QueuedAt, &queuedAt)
	meta.AddAttr(attrs, meta.Attrs.StartedAt, (*time.Time)(nil))
	meta.AddAttr(attrs, meta.Attrs.EndedAt, (*time.Time)(nil))
	meta.AddAttr(attrs, meta.Attrs.DynamicStatus, inngestgo.Ptr(enums.StepStatusQueued))
	addScheduledAtAttr(attrs, md)
	addEventsInputAttr(ctx, attrs, evts)
	addRunEventAttrs(attrs, md, evts)

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameRunQueued, &tracing.CreateSpanOptions{
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  queuedAt,
		EndTime:    queuedAt,
	})
}

// deferredScheduleMetadata extracts every valid inngest/deferred.schedule
// trigger event's DeferredScheduleMetadata from evts, skipping and logging
// any that fail to parse or validate.
func deferredScheduleMetadata(ctx context.Context, evts []json.RawMessage) []*event.DeferredScheduleMetadata {
	var out []*event.DeferredScheduleMetadata
	for _, raw := range evts {
		var evt event.Event
		if err := json.Unmarshal(raw, &evt); err != nil {
			continue
		}
		if evt.Name != consts.FnDeferScheduleName {
			continue
		}
		m, err := evt.DeferredScheduleMetadata()
		if err != nil {
			logger.StdlibLogger(ctx).Error("dualwrite: malformed deferred schedule metadata", "error", err)
			continue
		}
		if err := m.Validate(); err != nil {
			logger.StdlibLogger(ctx).Error("dualwrite: invalid deferred schedule metadata", "error", err)
			continue
		}
		out = append(out, m)
	}
	return out
}

// addDeferParentAttrs stamps the child run's DeferParentRunIDs/
// DeferParentFnSlug attrs from the run's deferred-schedule trigger events.
func addDeferParentAttrs(attrs *meta.SerializableAttrs, links []*event.DeferredScheduleMetadata) {
	if len(links) == 0 {
		return
	}
	var parentRunIDs []string
	var parentFnSlug string
	for _, m := range links {
		parentRunIDs = append(parentRunIDs, m.ParentRunID.String())
		parentFnSlug = m.ParentFnSlug
	}
	meta.AddAttr(attrs, meta.Attrs.DeferParentRunIDs, &parentRunIDs)
	meta.AddAttr(attrs, meta.Attrs.DeferParentFnSlug, &parentFnSlug)
}

func (l *listener) OnFunctionStarted(ctx context.Context, md sv2.Metadata, item queue.Item, evts []json.RawMessage) {
	// Not a point span: physical start is queuedAt, physical end is
	// md.Config.StartedAt.
	queuedAt := ulid.Time(md.ID.RunID.Time())
	attrs := meta.NewAttrSet()
	if !md.Config.StartedAt.IsZero() {
		meta.AddAttr(attrs, meta.Attrs.StartedAt, &md.Config.StartedAt)
	}
	meta.AddAttr(attrs, meta.Attrs.DynamicStatus, inngestgo.Ptr(enums.StepStatusRunning))
	addScheduledAtAttr(attrs, md)
	addEventsInputAttr(ctx, attrs, evts)
	addRunEventAttrs(attrs, md, evts)

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameRunStarted, &tracing.CreateSpanOptions{
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  queuedAt,
		EndTime:    md.Config.StartedAt,
	})
}

// runFinishedStatus derives the run's finished status from resp: a
// retryable resp.Err has already looped back through OnStepScheduled
// instead of reaching here, so only these two outcomes remain.
func runFinishedStatus(resp statev1.DriverResponse) enums.StepStatus {
	if resp.Err != nil {
		return enums.StepStatusFailed
	}
	return enums.StepStatusCompleted
}

func (l *listener) OnFunctionFinished(ctx context.Context, md sv2.Metadata, item queue.Item, evts []json.RawMessage, resp statev1.DriverResponse, now time.Time) {
	stepStatus := runFinishedStatus(resp)

	fnOutput, err := resp.GetTraceFunctionOutput()
	if err != nil {
		logger.StdlibLogger(ctx).Error("dualwrite: OnFunctionFinished failed to get function output", "error", err)
	}

	queuedAt := ulid.Time(md.ID.RunID.Time())
	start := md.Config.StartedAt
	if start.IsZero() {
		start = queuedAt
	}
	end := now
	mdPtr := safeMetadata(md)

	// Two spans, matching the real topology: a stable root "executor.run"
	// span (Seed=md.ID.RunID[:]) and a child nonstep span for the
	// function's own output event — see emitOnFunctionFinishedNonStepSpan
	// below.
	//
	// QueuedAt uses the run's own ULID-embedded timestamp, not
	// item.EnqueuedAt: item here is whichever queue.Item triggered this
	// specific finish call, which for a multi-step function isn't the run's
	// original enqueue.
	//
	// ScheduledAt comes from run state for the same reason: item.At would
	// be equally wrong. md.Config.ScheduledAt is fixed when the run is
	// scheduled (zero for state written before it was recorded, which
	// AddTimingAttrs then leaves unset).
	runAttrs := meta.NewAttrSet()
	meta.AddAttr(runAttrs, meta.Attrs.DynamicStatus, &stepStatus)
	addEventsInputAttr(ctx, runAttrs, evts)
	addRunEventAttrs(runAttrs, md, evts)
	tracing.AddTimingAttrs(runAttrs, queuedAt, md.Config.ScheduledAt, start, end)
	addRunSpanAttrs(runAttrs, mdPtr)
	// Mirrors executor.Finalize: production stamps the function output onto
	// both the nonstep span and the root run span, so this root span needs
	// the same attrs the nonstep span below gets via DriverResponseOutputAttrs.
	if fnOutput != "" {
		isFunctionOutput := true
		meta.AddAttr(runAttrs, meta.Attrs.IsFunctionOutput, &isFunctionOutput)
		meta.AddAttr(runAttrs, meta.Attrs.StepOutput, &fnOutput)
	}
	_, _ = l.createSpan(ctx, tracingv3.SpanNameRun, &tracing.CreateSpanOptions{
		Seed:       md.ID.RunID[:],
		Metadata:   mdPtr,
		QueueItem:  &item,
		StartTime:  queuedAt,
		EndTime:    end,
		Attributes: runAttrs,
	})

	// Emit the nonstep span before returning, so nothing reading trace data
	// ever observes this run as finished before its corresponding span
	// exists.
	l.emitOnFunctionFinishedNonStepSpan(ctx, mdPtr, item, resp, stepStatus, start, end)
}

// emitOnFunctionFinishedNonStepSpan creates the span for the function's own
// output event, a child of the root "executor.run" span (see
// OnFunctionFinished above), using the same Seed
// (tracing.NonStepDynamicSeed(item)) the real system's nonstep span uses, so
// a reader can correlate the two by identity. tracingv3.SpanNameError/
// SpanNameFinal split by outcome, rather than the real system's single
// meta.SpanNameNonStep name for both.
func (l *listener) emitOnFunctionFinishedNonStepSpan(ctx context.Context, mdPtr *sv2.Metadata, item queue.Item, resp statev1.DriverResponse, status enums.StepStatus, start, end time.Time) {
	// tracing.DriverResponseOutputAttrs is the same builder
	// executor.emitNonStepSpan uses, so this span's attrs match the real
	// one.
	attrs := tracing.DriverResponseOutputAttrs(&resp)
	meta.AddAttr(attrs, meta.Attrs.DynamicStatus, &status)
	if resp.Err != nil {
		attrs.AddErr(errors.New(*resp.Err))
	}
	tracing.AddTimingAttrs(attrs, item.EnqueuedAt, item.At, start, end)

	spanName := tracingv3.SpanNameFinal
	if status == enums.StepStatusFailed || status == enums.StepStatusErrored {
		spanName = tracingv3.SpanNameError
	}

	_, _ = l.createSpan(ctx, spanName, &tracing.CreateSpanOptions{
		Seed:       tracing.NonStepDynamicSeed(item),
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		StartTime:  start,
		EndTime:    end,
		Attributes: attrs,
	})
}

// OnFunctionCancelled writes the run's terminal root "executor.run" span with
// a Cancelled status — the same span (same Seed, so the same span ID)
// OnFunctionFinished writes for a run that completes or fails. The executor
// calls only this hook on cancellation, never OnFunctionFinished, so without
// it inngest.runs would keep the run's last Queued/Running row forever.
// started_at is the run state's own StartedAt: kept for a run cancelled
// mid-run, NULL for one cancelled before it ever started.
func (l *listener) OnFunctionCancelled(ctx context.Context, md sv2.Metadata, _ execution.CancelRequest, evts []json.RawMessage, now time.Time) {
	status := enums.StepStatusCancelled
	queuedAt := ulid.Time(md.ID.RunID.Time())
	mdPtr := safeMetadata(md)

	runAttrs := meta.NewAttrSet()
	meta.AddAttr(runAttrs, meta.Attrs.DynamicStatus, &status)
	addEventsInputAttr(ctx, runAttrs, evts)
	addRunEventAttrs(runAttrs, md, evts)
	tracing.AddTimingAttrs(runAttrs, queuedAt, md.Config.ScheduledAt, md.Config.StartedAt, now)
	if md.Config.StartedAt.IsZero() {
		// Explicitly nil, as in OnFunctionScheduled: otherwise
		// tracingv3.CreateSpan defaults started_at to StartTime (queuedAt).
		meta.AddAttr(runAttrs, meta.Attrs.StartedAt, (*time.Time)(nil))
	}
	addRunSpanAttrs(runAttrs, mdPtr)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameRun, &tracing.CreateSpanOptions{
		Seed:       md.ID.RunID[:],
		Metadata:   mdPtr,
		StartTime:  queuedAt,
		EndTime:    now,
		Attributes: runAttrs,
	})
}

// OnFunctionSkipped writes a skipped run's one and only row: skips happen
// before the run is scheduled, so there's no queued/started row to finish and
// the root run span carries the terminal Skipped status directly, w/ a NULL
// started_at and ended_at at the skip.
func (l *listener) OnFunctionSkipped(ctx context.Context, md sv2.Metadata, s execution.SkipState, now time.Time) {
	status := enums.StepStatusSkipped
	reason := s.Reason
	queuedAt := ulid.Time(md.ID.RunID.Time())
	mdPtr := safeMetadata(md)

	runAttrs := meta.NewAttrSet()
	meta.AddAttr(runAttrs, meta.Attrs.DynamicStatus, &status)
	meta.AddAttr(runAttrs, meta.Attrs.SkipReason, &reason)
	addEventsInputAttr(ctx, runAttrs, s.Events)
	addRunEventAttrs(runAttrs, md, s.Events)
	tracing.AddTimingAttrs(runAttrs, queuedAt, md.Config.ScheduledAt, time.Time{}, now)
	// Explicitly nil, as in OnFunctionCancelled: a skipped run never starts.
	meta.AddAttr(runAttrs, meta.Attrs.StartedAt, (*time.Time)(nil))
	addRunSpanAttrs(runAttrs, mdPtr)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameRun, &tracing.CreateSpanOptions{
		Seed:       md.ID.RunID[:],
		Metadata:   mdPtr,
		StartTime:  queuedAt,
		EndTime:    now,
		Attributes: runAttrs,
	})
}

// OnStepScheduled creates a point-in-time marker span (tracingv3.SpanNameStepPlanned)
// for when a step is scheduled — a distinct span kind from the real
// "executor.step" span, with its own random span_id rather than a seed
// derived from the step: reusing the eventual finished step span's identity
// here would collide with it once that span is inserted (this package only
// ever inserts, never updates in place — see SpanExporter's doc comment).
func (l *listener) OnStepScheduled(ctx context.Context, md sv2.Metadata, item queue.Item, stepName *string, now time.Time) {
	attrs := meta.NewAttrSet()
	if stepName != nil {
		meta.AddAttr(attrs, meta.Attrs.StepName, stepName)
	}

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameStepPlanned, &tracing.CreateSpanOptions{
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  now,
		EndTime:    now,
	})
}

func (l *listener) OnEventReceived(ctx context.Context, evt event.TrackedEvent) {
	event := evt.GetEvent()
	// A nil Data marshals to the JSON literal null, not {} — inngest.events'
	// event_data is NOT NULL DEFAULT '{}', but that default only applies to
	// a column omitted from the INSERT entirely, never to an explicit null
	// value, and this row always sets it. event.Meta needs no equivalent
	// substitution: it's a struct (EventMeta), never nil, so it always
	// marshals to a real JSON object. See addEventsInputAttr's identical
	// substitution for evts, for the same reason.
	if event.Data == nil {
		event.Data = map[string]any{}
	}
	eventDataBytes, err := json.Marshal(event.Data)
	if err != nil {
		logger.StdlibLogger(ctx).Error("dualwrite: failed to marshal event data", "event", sanitizeLogValue(event.Name), "error", err)
		return
	}

	eventMetaBytes, err := json.Marshal(event.Meta)
	if err != nil {
		logger.StdlibLogger(ctx).Error("dualwrite: failed to marshal event meta", "event", sanitizeLogValue(event.Name), "error", err)
		return
	}

	internalID := evt.GetInternalID()
	// NOTE: Use internalID.Timestamp() instead of time.Now() for ordering simplicity in queries
	receivedAt := internalID.Timestamp()

	l.sendEvent(ctx, tracingv3.Event{
		AccountID:  evt.GetAccountID(),
		EnvID:      evt.GetWorkspaceID(),
		InternalID: internalID,
		ReceivedAt: receivedAt,
		// TODO: source/source_id: event.TrackedEvent doesn't expose the
		// ingest source, so both stay unset (SourceID nil → NULL) until it does.
		Source:    "",
		EventID:   event.ID,
		EventName: event.Name,
		EventTS:   time.UnixMilli(event.Timestamp),
		EventData: json.RawMessage(eventDataBytes),
		EventV:    event.Version,
		EventMeta: json.RawMessage(eventMetaBytes),
	})
}

// OnExtendedTraceSpan creates the userland (extended-trace) span through
// this listener's own TracerProvider, same as every other span-producing
// hook, so the resulting row goes through the same spanExportRow conversion
// rather than a separate hand-rolled path. Tenant/run identity is set
// explicitly from span's own typed fields, since there's no sv2.Metadata
// here for addTenantAndDebugAttrs to read.
func (l *listener) OnExtendedTraceSpan(ctx context.Context, span execution.ExtendedTraceSpan) {
	attrs := meta.NewAttrSet()
	meta.AddAttr(attrs, meta.Attrs.AccountID, &span.AccountID)
	meta.AddAttr(attrs, meta.Attrs.EnvID, &span.EnvID)
	meta.AddAttr(attrs, meta.Attrs.AppID, &span.AppID)
	meta.AddAttr(attrs, meta.Attrs.FunctionID, &span.FunctionID)
	meta.AddAttr(attrs, meta.Attrs.RunID, &span.RunID)
	if span.FunctionSlug != "" {
		meta.AddAttr(attrs, meta.Attrs.FunctionSlug, &span.FunctionSlug)
	}
	if span.AppName != "" {
		meta.AddAttr(attrs, meta.Attrs.AppName, &span.AppName)
	}

	_, _ = l.createSpan(ctx, tracingv3.SpanNameExtendedTrace, &tracing.CreateSpanOptions{
		Debug:              &tracing.SpanDebugData{Location: "duckdb/tracing.listener.OnExtendedTraceSpan"},
		Attributes:         attrs,
		StartTime:          span.StartTime,
		EndTime:            span.EndTime,
		Parent:             span.Parent,
		RawOtelSpanOptions: []trace.SpanStartOption{trace.WithAttributes(span.Attributes...)},
		SpanID:             span.SpanID,
	})
}

// OnMetadataEntry writes one metadata emission directly into
// inngest.run_metadata — a standalone table, so (unlike OnExtendedTraceSpan)
// this builds a row by hand rather than creating a span. span_id is
// entry.Parent's own identity, the join key back to inngest.run_trace_spans.
// op (merge/set/delete/add) is intentionally not stored — see
// execution.MetadataEntry's doc comment.
func (l *listener) OnMetadataEntry(ctx context.Context, entry execution.MetadataEntry) {
	valuesByt, err := json.Marshal(entry.Values)
	if err != nil {
		logger.StdlibLogger(ctx).Error("dualwrite: failed to marshal metadata values", "kind", sanitizeLogValue(entry.Kind.String()), "error", err)
		return
	}

	spanID := tracing.SpanContextFromMetadata(entry.Parent).SpanID().String()

	createdAt := l.monotonicMetadataTimestamp(entry.RunID, spanID, entry.CreatedAt)

	m := tracingv3.RunMetadata{
		AccountID:    entry.AccountID,
		EnvID:        entry.EnvID,
		AppID:        entry.AppID,
		AppName:      entry.AppName,
		FunctionID:   entry.FunctionID,
		FunctionSlug: entry.FunctionSlug,
		RunID:        entry.RunID,
		RunQueuedAt:  ulid.Time(entry.RunID.Time()),
		SpanID:       spanID,
		Scope:        entry.Scope.String(),
		Kind:         entry.Kind.Suffix(),
		IsUser:       entry.Kind.IsUser(),
		Values:       json.RawMessage(valuesByt),
		CreatedAt:    createdAt,
		StepIndex:    entry.StepIndex,
		StepAttempt:  entry.StepAttempt,
	}
	if entry.StepID != "" {
		m.StepID = &entry.StepID
	}
	if entry.StepType != "" {
		m.StepType = &entry.StepType
	}

	l.sendMetadata(ctx, m)
}

// monotonicMetadataTimestamp ensures back-to-back OnMetadataEntry calls for
// the same (run_id, span_id) that land in the same microsecond (or within 1ms
// behind a bumped cursor) receive strictly increasing microsecond timestamps
// so ClickHouse DateTime64(6) preserves emission order (e.g. experiment
// followed by score in one batch). Intentionally backdated timestamps (>1ms
// earlier) are preserved as-is.
func (l *listener) monotonicMetadataTimestamp(runID ulid.ULID, spanID string, ts time.Time) time.Time {
	if ts.IsZero() {
		return ts
	}
	l.metaTimeMu.Lock()
	defer l.metaTimeMu.Unlock()

	if l.lastMetaCreatedAt == nil {
		l.lastMetaCreatedAt = make(map[metaTimeKey]time.Time)
	}
	key := metaTimeKey{runID: runID, spanID: spanID}
	trunc := ts.Truncate(time.Microsecond)

	if last, ok := l.lastMetaCreatedAt[key]; ok && !trunc.After(last) {
		if last.Sub(trunc) < time.Millisecond {
			trunc = last.Add(time.Microsecond)
			l.lastMetaCreatedAt[key] = trunc
			return trunc
		}
		return ts
	}

	if len(l.lastMetaCreatedAt) >= maxMetaTimeKeys {
		// Evict entries that are more than 1ms behind ts (they can never hit
		// the bump window again); clear if still full to stay strictly bounded.
		for k, v := range l.lastMetaCreatedAt {
			if trunc.Sub(v) >= time.Millisecond {
				delete(l.lastMetaCreatedAt, k)
			}
		}
		if len(l.lastMetaCreatedAt) >= maxMetaTimeKeys {
			clear(l.lastMetaCreatedAt)
		}
	}
	l.lastMetaCreatedAt[key] = trunc
	return ts
}

// OnDeferAdd writes the run's own executor.defer span. Multiple physical
// rows can exist for the same logical defer (this row, and later an Abort
// row from OnDeferAbort); duckdbquery's read side (GetRunDefers) groups them
// by the defer.hashed_id attribute rather than needing a dedicated
// dynamic_span_id column, so this span gets no Seed and its span_id is left
// to the normal ID generator.
func (l *listener) OnDeferAdd(ctx context.Context, md sv2.Metadata, d sv2.Defer, userlandID string, now time.Time) {
	mdPtr := safeMetadata(md)
	eventID, err := event.DeferEventID(md.ID.RunID, d.HashedID)
	if err != nil {
		logger.StdlibLogger(ctx).Error("dualwrite: failed to compute defer event ID", "error", err, "run_id", md.ID.RunID.String(), "hashed_id", sanitizeLogValue(d.HashedID))
	}

	_, _ = l.createSpan(ctx, tracingv3.SpanNameDefer, &tracing.CreateSpanOptions{
		Metadata:  mdPtr,
		Parent:    tracing.RunSpanRefFromMetadata(mdPtr),
		StartTime: now,
		EndTime:   now,
		Attributes: meta.NewAttrSet(
			meta.Attr(meta.Attrs.DeferHashedID, &d.HashedID),
			meta.Attr(meta.Attrs.DeferUserlandID, &userlandID),
			meta.Attr(meta.Attrs.DeferFnSlug, &d.FnSlug),
			meta.Attr(meta.Attrs.DeferStatus, &d.ScheduleStatus),
			meta.Attr(meta.Attrs.DeferEventID, &eventID),
		),
	})
}

// OnDeferAbort re-emits the defer's executor.defer span (same
// defer.hashed_id as OnDeferAdd, but its own random span_id) with
// status=Aborted, now also carrying fn_slug/userland_id so every abort row
// is self-describing.
func (l *listener) OnDeferAbort(ctx context.Context, md sv2.Metadata, hashedID, fnSlug, userlandID string, now time.Time) {
	mdPtr := safeMetadata(md)
	eventID, err := event.DeferEventID(md.ID.RunID, hashedID)
	if err != nil {
		logger.StdlibLogger(ctx).Error("dualwrite: failed to compute defer event ID", "error", err, "run_id", md.ID.RunID.String(), "hashed_id", sanitizeLogValue(hashedID))
	}

	status := enums.DeferStatusAborted
	_, _ = l.createSpan(ctx, tracingv3.SpanNameDefer, &tracing.CreateSpanOptions{
		Metadata:  mdPtr,
		Parent:    tracing.RunSpanRefFromMetadata(mdPtr),
		StartTime: now,
		EndTime:   now,
		Attributes: meta.NewAttrSet(
			meta.Attr(meta.Attrs.DeferHashedID, &hashedID),
			meta.Attr(meta.Attrs.DeferFnSlug, &fnSlug),
			meta.Attr(meta.Attrs.DeferUserlandID, &userlandID),
			meta.Attr(meta.Attrs.DeferStatus, &status),
			meta.Attr(meta.Attrs.DeferEventID, &eventID),
		),
	})
}

// The per-step hooks below create real spans through l.tp, using the same
// Seed values the real system's CreateSpan calls use for that step, so a
// span here lines up with the real one by span_id/trace_id.
//
// The three pause-backed opcodes (wait-for-event, wait-for-signal, invoke)
// each create two spans: a point-in-time marker when the pause begins, and
// a second span spanning the pause's full duration with a deterministic
// span_id.
//
// OnStepFinished's span (tracingv3.SpanNameExecution) gets a random span_id
// rather than a deterministic one: it fires once per SDK request, which may
// cover several steps or none, so there's no single step identity to key
// off of.
//
// OnStepStarted is not implemented — it carries too little to put on a
// span — and is covered as a no-op by execution.NoopSyncLifecycleListener.

// stepTiming replicates executor.opcodeTiming's fallback logic: gen.Timing
// is only populated by newer SDKs, so it can come back zero — this package
// has no RunContext, so it falls back to the run's own
// md.Config.StartedAt/now instead.
func stepTiming(item queue.Item, md sv2.Metadata, gen *statev1.GeneratorOpcode, now time.Time) (queuedAt, scheduledAt, startedAt, endedAt time.Time) {
	queuedAt = item.EnqueuedAt
	scheduledAt = item.At
	if scheduledAt.Before(queuedAt) {
		scheduledAt = queuedAt
	}

	// interval.Interval{}.Start() decodes an unset Timing as the Unix epoch,
	// not time.Time's zero value, so check explicitly rather than relying on
	// startedAt.IsZero() below.
	if gen != nil && gen.Timing != (interval.Interval{}) {
		startedAt = gen.Timing.Start()
		endedAt = gen.Timing.End()
	}

	if startedAt.IsZero() || startedAt.Before(queuedAt) {
		startedAt = md.Config.StartedAt
	}
	if endedAt.IsZero() || endedAt.Before(startedAt) {
		endedAt = now
	}

	return queuedAt, scheduledAt, startedAt, endedAt
}

// stepAttrs builds the attribute set for a real "executor.step" span
// (OnSleep/OnStepRunFinished/OnStepGatewayRequestFinished): the same
// tracing.GeneratorAttrs builder and timing attrs the real spans use.
// Returns startedAt/endedAt too, so callers can reuse them as the span's own
// start/end.
func stepAttrs(gen *statev1.GeneratorOpcode, item queue.Item, md sv2.Metadata, now time.Time) (attrs *meta.SerializableAttrs, startedAt, endedAt time.Time) {
	attrs = tracing.GeneratorAttrs(gen)
	queuedAt, scheduledAt, startedAt, endedAt := stepTiming(item, md, gen, now)
	tracing.AddTimingAttrs(attrs, queuedAt, scheduledAt, startedAt, endedAt)
	return attrs, startedAt, endedAt
}

func (l *listener) OnSleep(ctx context.Context, md sv2.Metadata, item queue.Item, gen statev1.GeneratorOpcode, _ time.Time, now time.Time) {
	// tracing.GeneratorAttrs already sets StepSleepDuration from the step's
	// configured duration, so there's nothing to add on top of it here.
	attrs, startedAt, endedAt := stepAttrs(&gen, item, md, now)

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameStep, &tracing.CreateSpanOptions{
		Seed:       tracing.SleepStepDynamicSeed(gen.ID),
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  startedAt,
		EndTime:    endedAt,
	})
}

func (l *listener) OnWaitForEvent(ctx context.Context, md sv2.Metadata, item queue.Item, gen statev1.GeneratorOpcode, pause statev1.Pause) {
	// tracing.GeneratorAttrs already handles OpcodeWaitForEvent
	// (StepWaitForEventName/If, StepWaitExpiry), same as OnSleep via
	// stepAttrs.
	l.createPauseStartedSpan(ctx, md, item, tracing.GeneratorAttrs(&gen), pause)
}

func (l *listener) OnWaitForEventResumed(ctx context.Context, md sv2.Metadata, pause statev1.Pause, r execution.ResumeRequest, now time.Time) {
	l.createPauseSpan(ctx, md, pause, r, now)
}

func (l *listener) OnWaitForSignal(ctx context.Context, md sv2.Metadata, item queue.Item, gen statev1.GeneratorOpcode, pause statev1.Pause) {
	l.createPauseStartedSpan(ctx, md, item, tracing.GeneratorAttrs(&gen), pause)
}

func (l *listener) OnWaitForSignalResumed(ctx context.Context, md sv2.Metadata, pause statev1.Pause, r execution.ResumeRequest, now time.Time) {
	l.createPauseSpan(ctx, md, pause, r, now)
}

func (l *listener) OnInvokeFunction(ctx context.Context, md sv2.Metadata, item queue.Item, gen statev1.GeneratorOpcode, _ event.Event) {
	l.createPauseStartedSpan(ctx, md, item, tracing.GeneratorAttrs(&gen), statev1.Pause{})
}

func (l *listener) OnInvokeFunctionResumed(ctx context.Context, md sv2.Metadata, pause statev1.Pause, r execution.ResumeRequest, now time.Time) {
	l.createPauseSpan(ctx, md, pause, r, now)
}

// createPauseStartedSpan creates the point-in-time marker span for when a
// pause begins, dated to the pause's own CreatedAt. OnInvokeFunction passes
// a zero Pause; CreateSpanOptions defaults StartTime to "now" in that case.
func (l *listener) createPauseStartedSpan(ctx context.Context, md sv2.Metadata, item queue.Item, attrs *meta.SerializableAttrs, pause statev1.Pause) {
	// ScheduledAt is never allowed to precede the pause's own CreatedAt.
	scheduledAt := item.At
	if scheduledAt.Before(pause.CreatedAt) {
		scheduledAt = pause.CreatedAt
	}
	if !scheduledAt.IsZero() {
		meta.AddAttr(attrs, meta.Attrs.ScheduledAt, &scheduledAt)
	}

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameStepPauseStarted, &tracing.CreateSpanOptions{
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  pause.CreatedAt,
	})
}

// createPauseSpan creates the span encompassing a pause's full duration —
// called at resume time, from pause.CreatedAt through to now. Its Seed is
// the same tracing.FinalizedStepDynamicSeed the step's eventual finished
// span uses, so a reader can correlate the two by identity.
func (l *listener) createPauseSpan(ctx context.Context, md sv2.Metadata, pause statev1.Pause, r execution.ResumeRequest, now time.Time) {
	attrs := resumeAttrs(pause, r)
	// A timeout is an expected outcome, not a failure.
	status := enums.StepStatusCompleted
	if r.IsTimeout {
		status = enums.StepStatusTimedOut
	}
	meta.AddAttr(attrs, meta.Attrs.DynamicStatus, &status)

	// QueuedAt/ScheduledAt fall back to pause.CreatedAt, the only timestamp
	// available here. now is the caller's own resume-time timestamp, and
	// must be passed as EndTime so the tracer adds the EndedAt attribute.
	tracing.AddTimingAttrs(attrs, pause.CreatedAt, pause.CreatedAt, time.Time{}, now)

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameStep, &tracing.CreateSpanOptions{
		Seed:       tracing.FinalizedStepDynamicSeed(pause.Outgoing),
		Metadata:   mdPtr,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		StartTime:  pause.CreatedAt,
		EndTime:    now,
		Attributes: attrs,
	})
}

// resumeAttrs is shared by the three *Resumed hooks above: StepID/StepOp
// are recoverable from pause alone (StepID from pause.Outgoing, StepOp from
// whichever of pause.IsWaitForEvent()/IsInvoke()/IsSignal() matches). Unlike
// the real system's tracing.ResumeAttrs, this sets every opcode-specific
// field explicitly rather than relying on a read-time merge with the
// pause-started span's fragment — this package's flat model never merges
// rows.
func resumeAttrs(pause statev1.Pause, r execution.ResumeRequest) *meta.SerializableAttrs {
	attrs := meta.NewAttrSet()
	name := r.StepName
	if name == "" {
		name = pause.StepName
	}
	if name != "" {
		meta.AddAttr(attrs, meta.Attrs.StepName, &name)
	}
	// pause.Outgoing is the step's own ID, set unconditionally since every
	// pause type carries it (unlike the opcode-specific fields below).
	if pause.Outgoing != "" {
		meta.AddAttr(attrs, meta.Attrs.StepID, &pause.Outgoing)
	}
	if pause.StepUserland != nil {
		meta.AddAttr(attrs, meta.Attrs.StepUserlandID, &pause.StepUserland.ID)
		meta.AddAttr(attrs, meta.Attrs.StepUserlandIndex, &pause.StepUserland.Index)
	}

	switch {
	case pause.IsWaitForEvent():
		op := enums.OpcodeWaitForEvent
		meta.AddAttr(attrs, meta.Attrs.StepOp, &op)
		if pause.Event != nil {
			meta.AddAttr(attrs, meta.Attrs.StepWaitForEventName, pause.Event)
		}
		if pause.Expression != nil {
			meta.AddAttr(attrs, meta.Attrs.StepWaitForEventIf, pause.Expression)
		}
		if r.EventID != nil {
			meta.AddAttr(attrs, meta.Attrs.StepWaitForEventMatchedID, r.EventID)
		}
	case pause.IsInvoke():
		op := enums.OpcodeInvokeFunction
		meta.AddAttr(attrs, meta.Attrs.StepOp, &op)
		if pause.InvokeTargetFnID != nil {
			meta.AddAttr(attrs, meta.Attrs.StepInvokeFunctionID, pause.InvokeTargetFnID)
		}
		// TriggeringEventID holds the invocation event's own ID for an
		// invoke pause specifically, not "the event that triggered the
		// original run" as its generic doc comment suggests.
		if pause.TriggeringEventID != nil {
			if id, err := ulid.Parse(*pause.TriggeringEventID); err == nil {
				meta.AddAttr(attrs, meta.Attrs.StepInvokeTriggerEventID, &id)
			}
		}
		if r.EventID != nil {
			meta.AddAttr(attrs, meta.Attrs.StepInvokeFinishEventID, r.EventID)
		}
		if r.RunID != nil {
			meta.AddAttr(attrs, meta.Attrs.StepInvokeRunID, r.RunID)
		}
	case pause.IsSignal():
		op := enums.OpcodeWaitForSignal
		meta.AddAttr(attrs, meta.Attrs.StepOp, &op)
		if pause.SignalID != nil {
			meta.AddAttr(attrs, meta.Attrs.StepSignalName, pause.SignalID)
		}
	}

	if expiry := time.Time(pause.Expires); !expiry.IsZero() {
		meta.AddAttr(attrs, meta.Attrs.StepWaitExpiry, &expiry)
	}
	meta.AddAttr(attrs, meta.Attrs.StepWaitExpired, &r.IsTimeout)

	return attrs
}

func (l *listener) OnStepGatewayRequestFinished(ctx context.Context, md sv2.Metadata, item queue.Item, _ inngest.Edge, gen statev1.GeneratorOpcode, _ *http.Response, userErr *statev1.UserError, status enums.StepStatus, attempt int, now time.Time) {
	attrs, startedAt, endedAt := stepAttrs(&gen, item, md, now)
	if userErr != nil {
		attrs.AddErr(errors.New(userErr.Message))
	}
	meta.AddAttr(attrs, meta.Attrs.DynamicStatus, &status)
	meta.AddAttr(attrs, meta.Attrs.StepAttempt, &attempt)

	seed := tracing.FinalizedStepDynamicSeed(gen.ID)
	if status == enums.StepStatusErrored {
		seed = tracing.RetryStepDynamicSeed(gen.ID, attempt)
	}

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameStep, &tracing.CreateSpanOptions{
		Seed:       seed,
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  startedAt,
		EndTime:    endedAt,
	})
}

// OnStepRunFinished creates a span for a plain step.run step completing —
// see executor.handleGeneratorStep, which uses the same seed
// (tracing.FinalizedStepDynamicSeed(gen.ID)).
func (l *listener) OnStepRunFinished(ctx context.Context, md sv2.Metadata, item queue.Item, _ inngest.Edge, gen statev1.GeneratorOpcode, now time.Time) {
	// tracing.GeneratorAttrs already sets StepOutput, so only DynamicStatus
	// and StepAttempt need setting here.
	attrs, startedAt, endedAt := stepAttrs(&gen, item, md, now)
	status := enums.StepStatusCompleted
	meta.AddAttr(attrs, meta.Attrs.DynamicStatus, &status)
	attempt := item.Attempt
	meta.AddAttr(attrs, meta.Attrs.StepAttempt, &attempt)

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameStep, &tracing.CreateSpanOptions{
		Seed:       tracing.FinalizedStepDynamicSeed(gen.ID),
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  startedAt,
		EndTime:    endedAt,
	})
}

// OnStepRunFailed creates a span for a plain step.run step erroring or
// failing. status is Errored when the step will be retried, else Failed; a
// retry gets a per-attempt seed distinct from the step's eventual finalized
// span, while Failed reuses the same finalized seed as OnStepRunFinished.
func (l *listener) OnStepRunFailed(ctx context.Context, md sv2.Metadata, item queue.Item, _ inngest.Edge, gen statev1.GeneratorOpcode, status enums.StepStatus, attempt int, now time.Time) {
	attrs, startedAt, endedAt := stepAttrs(&gen, item, md, now)
	meta.AddAttr(attrs, meta.Attrs.DynamicStatus, &status)
	meta.AddAttr(attrs, meta.Attrs.StepAttempt, &attempt)

	seed := tracing.FinalizedStepDynamicSeed(gen.ID)
	if status == enums.StepStatusErrored {
		seed = tracing.RetryStepDynamicSeed(gen.ID, attempt)
	}

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameStep, &tracing.CreateSpanOptions{
		Seed:       seed,
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  startedAt,
		EndTime:    endedAt,
	})
}

// OnStepFinished creates a span for tracingv3.SpanNameExecution, with a
// random span_id (see the doc comment above OnSleep). resp may be nil — a
// request-level failure before any response was parsed.
func (l *listener) OnStepFinished(ctx context.Context, md sv2.Metadata, item queue.Item, _ inngest.Edge, resp *statev1.DriverResponse, stepErr error, reqStart time.Time, now time.Time) {
	// This span covers the whole SDK request, which may span several steps
	// or none, so no step-specific attributes belong here.
	attrs := meta.NewAttrSet()

	status := enums.StepStatusCompleted
	switch {
	case stepErr != nil:
		status = enums.StepStatusFailed
		attrs.AddErr(stepErr)
	case resp != nil && resp.Err != nil:
		status = enums.StepStatusFailed
		attrs.AddErr(errors.New(*resp.Err))
	case resp != nil && resp.UserError != nil:
		status = enums.StepStatusFailed
		attrs.AddErr(errors.New(resp.UserError.Message))
	}
	meta.AddAttr(attrs, meta.Attrs.DynamicStatus, &status)

	// end is "now"; start is reqStart, captured immediately before the
	// request was sent.
	end := now
	start := reqStart
	if start.IsZero() {
		start = end
	}
	if resp != nil {
		fnOutput, err := resp.GetTraceFunctionOutput()
		if err == nil && fnOutput != "" {
			meta.AddAttr(attrs, meta.Attrs.StepOutput, &fnOutput)
		}
		// Same redaction tracing.DriverResponseMetadataAttrs applies.
		redactedHeaders := headers.Compact(headers.Redact(resp.Header))
		meta.AddAttr(attrs, meta.Attrs.ResponseHeaders, &redactedHeaders)

		// Same fallback tracing.DriverResponseOutputAttrs uses: resp.OutputSize is
		// the driver-reported payload size, but falls back to the extracted
		// function output's own length when the driver didn't report one.
		size := resp.OutputSize
		if size == 0 && fnOutput != "" {
			size = len(fnOutput)
		}
		meta.AddAttr(attrs, meta.Attrs.ResponseOutputSize, &size)
		meta.AddAttr(attrs, meta.Attrs.ResponseStatusCode, &resp.StatusCode)

		// Every opcode the SDK reported in this response, the same debugging
		// attribute tracing.DriverResponseMetadataAttrs always adds regardless of
		// how many ops the response carries.
		steps := make(meta.ResponseOps, len(resp.Generator))
		for i, s := range resp.Generator {
			steps[i] = meta.ResponseOp{Op: s.Op, ID: s.ID, Name: s.Name}
		}
		meta.AddAttr(attrs, meta.Attrs.ResponseSteps, &steps)
	}

	mdPtr := safeMetadata(md)
	_, _ = l.createSpan(ctx, tracingv3.SpanNameExecution, &tracing.CreateSpanOptions{
		Metadata:   mdPtr,
		QueueItem:  &item,
		Parent:     tracing.RunSpanRefFromMetadata(mdPtr),
		Attributes: attrs,
		StartTime:  start,
		EndTime:    end,
	})

	// A retryable failure never reaches OnFunctionFinished — the executor
	// loops back through OnStepScheduled instead — so this is the only place
	// its nonstep span would otherwise be missed.
	if resp != nil && resp.Err != nil && resp.Retryable() {
		l.emitOnFunctionFinishedNonStepSpan(ctx, mdPtr, item, *resp, enums.StepStatusErrored, start, end)
	}
}

// Option configures NewWithInserter, NewWithSink, and NewBatchingSink.
type Option func(*setupOpts)

type setupOpts struct {
	spansCap, eventsCap, metadataCap int
	batchMaxSize                     int
	batchInterval                    time.Duration
	classifier                       tracingv3.FlushErrorClassifier
	backendName                      string
	maxAttempts                      int
	retryBaseDelay                   time.Duration
	retryMaxDelay                    time.Duration
}

func defaultSetupOpts() setupOpts {
	return setupOpts{
		spansCap:      10_000,
		eventsCap:     10_000,
		metadataCap:   10_000,
		batchMaxSize:  10_000,
		batchInterval: 200 * time.Millisecond,
	}
}

// WithBatchInterval sets how long each table's batcher buffers before
// flushing (default 200ms).
func WithBatchInterval(d time.Duration) Option {
	return func(o *setupOpts) { o.batchInterval = d }
}

// WithBatchMaxSize sets the maximum number of entities buffered before
// triggering an immediate flush (default 10,000).
func WithBatchMaxSize(n int) Option {
	return func(o *setupOpts) { o.batchMaxSize = n }
}

// WithErrorClassifier sets a custom backend FlushErrorClassifier for the
// batcher. When omitted, NewBatchingSink uses ins.(tracingv3.FlushErrorClassifier)
// if implemented by the inserter.
func WithErrorClassifier(c tracingv3.FlushErrorClassifier) Option {
	return func(o *setupOpts) { o.classifier = c }
}

// WithBackendName labels the backend in terminal-disabled warning logs
// (e.g. "clickhouse", "duckdb").
func WithBackendName(name string) Option {
	return func(o *setupOpts) { o.backendName = name }
}

// WithRetryBounds overrides retry attempts and backoff delays for transient
// flush errors (primarily for tests). Zero values keep the package defaults.
func WithRetryBounds(maxAttempts int, baseDelay, maxDelay time.Duration) Option {
	return func(o *setupOpts) {
		o.maxAttempts = maxAttempts
		o.retryBaseDelay = baseDelay
		o.retryMaxDelay = maxDelay
	}
}

// Closer is implemented by the listener returned by NewWithInserter and
// NewWithSink. Callers hold an execution.SyncLifecycleListener, so reaching
// this requires a type assertion (`l.(listener.Closer)`).
type Closer interface {
	// Close stops span export and closes the listener's Sink (for
	// NewWithInserter, draining its batchers and closing the inserter if it
	// implements Close() error). Call at most once.
	Close(ctx context.Context) error
}

// NewWithInserter returns a listener whose entities are buffered and batched
// in process (NewBatchingSink) and flushed through ins. Close stops the
// batchers and closes ins if it implements interface{ Close() error }.
func NewWithInserter(ins tracingv3.Inserter, opts ...Option) execution.SyncLifecycleListener {
	return NewWithSink(NewBatchingSink(ins, opts...), opts...)
}

// NewWithSink returns an execution.SyncLifecycleListener that hands every
// entity it builds to sink: events and metadata directly from their hooks,
// spans through the listener's own TracerProvider and SpanExporter. Use this
// when the destination does its own buffering (e.g. an async Kafka producer).
// Close closes sink if it implements interface{ Close(context.Context) error }.
func NewWithSink(sink tracingv3.Sink, opts ...Option) execution.SyncLifecycleListener {
	o := defaultSetupOpts()
	for _, apply := range opts {
		if apply != nil {
			apply(&o)
		}
	}

	l := newListenerWithSink(sink)
	l.tp = newListenerTracerProvider(&SpanExporter{sink: sink}, o.batchInterval)
	return l
}

// Close implements Closer. It closes the Sink if it implements
// interface{ Close(context.Context) error } (BatchingSink drains its batchers
// and closes its Inserter). The TracerProvider needs no shutdown of its own:
// it exports synchronously (SimpleSpanProcessor), so nothing is buffered in it.
func (l *listener) Close(ctx context.Context) error {
	if c, ok := l.sink.(interface{ Close(context.Context) error }); ok {
		return c.Close(ctx)
	}
	return nil
}

// sanitizeLogValue strips CR/LF from a user-supplied string before logging to
// prevent log injection (CodeQL go/log-injection).
func sanitizeLogValue(v string) string {
	v = strings.ReplaceAll(v, "\n", "")
	v = strings.ReplaceAll(v, "\r", "")
	return v
}
