package tracing

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/execution/queue"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/inngest/inngest/pkg/tracing/meta"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// runsMaterializingSpanNames are the only span names runsInsertSQL
// promotes into a row in inngest.runs.
var runsMaterializingSpanNames = []string{"executor.run", "executor.run.queued", "executor.run.started"}

// newListenerTracerProvider returns a tracingv3.TracerProvider private to
// one listener: every hook in listener.go that creates a span goes through
// it (l.tp.CreateSpan(...)) with the same CreateSpanOptions/Seed/Parent
// plumbing executor.go's own e.tracerProvider uses, getting identity
// computation and Seed/Parent semantics from the one real implementation
// rather than a second, hand-maintained one.
//
// It uses pkg/tracing/v3 rather than pkg/tracing's own TracerProvider: that
// package's executionProcessor leans on ambient, context-derived state this
// package has no way to read, so every hook below sets the equivalent
// attributes explicitly instead (see addTenantAndDebugAttrs, called from
// l.createSpan).
//
// It's a separate TracerProvider from the process's real one (pkg/devserver
// wires that one straight to sqlite) because which spans this package
// emits, and with what attributes, is expected to diverge over time — see
// SpanExporter's doc comment.
func newListenerTracerProvider(se *SpanExporter, batchTimeout time.Duration) tracingv3.TracerProvider {
	return tracingv3.NewOtelTracerProvider(se, batchTimeout)
}

// addTenantAndDebugAttrs replicates the always-on part of pkg/tracing's
// executionProcessor.OnStart (the part that runs for every span with
// Metadata set — see AddMetadataTenantAttrs), since this package's
// TracerProvider doesn't run that processor and would otherwise drop these
// from every span it creates.
func addTenantAndDebugAttrs(attrs *meta.SerializableAttrs, md *sv2.Metadata) {
	if md == nil {
		return
	}
	tracing.AddMetadataTenantAttrs(attrs, md.ID)
	if name := md.Config.AppName(); name != "" {
		meta.AddAttr(attrs, meta.Attrs.AppName, &name)
	}
	meta.AddAttr(attrs, meta.Attrs.FunctionSlug, new(md.Config.FunctionSlug()))
}

// addQueueItemAttrs sets GroupID from a queue.Item on every span that has
// one available — see addTenantAndDebugAttrs' doc comment for why this
// package sets it explicitly rather than relying on ambient state. Called
// from createSpan for every hook that sets CreateSpanOptions.QueueItem, so
// no per-hook wiring is needed.
func addQueueItemAttrs(attrs *meta.SerializableAttrs, item *queue.Item) {
	if item == nil || item.GroupID == "" {
		return
	}
	meta.AddAttr(attrs, meta.Attrs.GroupID, &item.GroupID)
}

// addRunSpanAttrs replicates executionProcessor.OnStart's meta.SpanNameRun
// case for OnFunctionFinished's span, the only hook in this package that
// uses that name: FunctionVersion, EventIDs, CronSchedule,
// BatchID/BatchTimestamp, and a QueuedAt fallback from the run ID's own
// embedded timestamp.
func addRunSpanAttrs(attrs *meta.SerializableAttrs, md *sv2.Metadata) {
	if md == nil {
		return
	}

	queuedAt := md.ID.RunID.Timestamp()
	meta.AddAttrIfUnset(attrs, meta.Attrs.QueuedAt, &queuedAt)

	meta.AddAttr(attrs, meta.Attrs.FunctionVersion, &md.Config.FunctionVersion)

	eventIDs := make([]string, len(md.Config.EventIDs))
	for i, id := range md.Config.EventIDs {
		eventIDs[i] = id.String()
	}
	meta.AddAttr(attrs, meta.Attrs.EventIDs, &eventIDs)

	if cron := md.Config.CronSchedule(); cron != nil {
		meta.AddAttr(attrs, meta.Attrs.CronSchedule, cron)
	}

	if md.Config.BatchID != nil {
		batchTS := md.Config.BatchID.Timestamp()
		meta.AddAttr(attrs, meta.Attrs.BatchID, md.Config.BatchID)
		meta.AddAttr(attrs, meta.Attrs.BatchTimestamp, &batchTS)
	}
}

// SpanExporter is a standalone sdktrace.SpanExporter backing the listener's
// private TracerProvider (see newListenerTracerProvider). Every span the
// listener's hooks create — via l.tp.CreateSpan, never by hand — arrives here
// as a real OTel ReadOnlySpan, is converted into a Span the same way
// pkg/tracing/tracer_sqlc.go's dbExporter converts one for pkg/db/sqlite's
// `spans` table (see spanExportRow), so the same span, by the same
// span_id/trace_id, lands equivalently in both stores, and is handed to the
// listener's Sink. It's a deliberately separate exporter (rather than folding
// into dbExporter, or wiring into the process's real TracerProvider) because
// which spans and which attributes this package emits is expected to diverge
// from sqlite over time.
type SpanExporter struct {
	sink tracingv3.Sink
}

// ExportSpans implements sdktrace.SpanExporter. The listener's private
// TracerProvider uses a SimpleSpanProcessor (see NewOtelTracerProvider), so
// this runs synchronously on the calling hook's own goroutine — but it does
// no I/O of its own: converting a span and calling the Sink (which must not
// block) is exactly as cheap as every other hook body in this package.
func (se *SpanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	for _, span := range spans {
		s, ok := spanExportRow(ctx, span)
		if !ok {
			continue
		}
		se.sink.SendSpan(ctx, s)
	}
	return nil
}

// Shutdown implements sdktrace.SpanExporter. It's a no-op: the Sink is shared
// with the listener's other hooks, and listener.Close owns closing it.
func (se *SpanExporter) Shutdown(context.Context) error { return nil }

// spanExportRow converts one real OTel span into an inngest.run_trace_spans
// row, mirroring pkg/tracing/tracer_sqlc.go's dbExporter.ExportSpans
// attribute extraction almost exactly — except using meta.AttrsByKey's
// WrapValue rather than a plain kv.Value.AsInterface(), so a JSON-typed
// attribute round-trips as json.RawMessage instead of a double-encoded
// string. ok is false when the span can't be stored (missing/invalid run
// ID, or a marshaling failure) — attributes is NOT NULL, so a row silently
// missing whatever it was trying to say is worse than not emitting it at
// all.
func spanExportRow(ctx context.Context, span sdktrace.ReadOnlySpan) (s tracingv3.Span, ok bool) {
	traceID := span.SpanContext().TraceID().String()
	spanID := span.SpanContext().SpanID().String()
	parentID := span.Parent().SpanID().String()

	var accountID, envID, appID, appName, functionID, functionSlug, runID string
	var output, input any

	attrs := make(map[string]any)
	for _, attr := range span.Attributes() {
		key := string(attr.Key)

		switch key {
		case meta.Attrs.StepOutput.Key():
			output = attr.Value.AsInterface()
			continue
		case meta.Attrs.EventsInput.Key(), meta.Attrs.StepInput.Key():
			input = attr.Value.AsInterface()
			continue
		case meta.Attrs.AccountID.Key():
			accountID = attr.Value.AsString()
		case meta.Attrs.EnvID.Key():
			envID = attr.Value.AsString()
		case meta.Attrs.RunID.Key():
			runID = attr.Value.AsString()
		case meta.Attrs.AppID.Key():
			appID = attr.Value.AsString()
		case meta.Attrs.AppName.Key():
			appName = attr.Value.AsString()
		case meta.Attrs.FunctionID.Key():
			functionID = attr.Value.AsString()
		case meta.Attrs.FunctionSlug.Key():
			functionSlug = attr.Value.AsString()
		case meta.Attrs.DynamicTraceID.Key():
			traceID = attr.Value.AsString()
		}

		if s, ok := meta.AttrsByKey[key]; ok {
			attrs[key] = s.WrapValue(attr.Value)
		} else {
			attrs[key] = attr.Value.AsInterface()
		}
	}

	l := logger.StdlibLogger(ctx)

	if runID == "" {
		l.Error("dualwrite: span export missing run ID", "span_id", spanID, "trace_id", traceID, "name", span.Name())
		return tracingv3.Span{}, false
	}
	rid, err := ulid.Parse(runID)
	if err != nil {
		l.Error("dualwrite: span export run ID is not a valid ULID", "run_id", runID, "error", err)
		return tracingv3.Span{}, false
	}
	acctUUID, err := parseOptionalUUID(accountID)
	if err != nil {
		l.Error("dualwrite: span export account ID is not a valid UUID", "account_id", accountID, "error", err)
		return tracingv3.Span{}, false
	}
	envUUID, err := parseOptionalUUID(envID)
	if err != nil {
		l.Error("dualwrite: span export env ID is not a valid UUID", "env_id", envID, "error", err)
		return tracingv3.Span{}, false
	}
	appUUID, err := parseOptionalUUID(appID)
	if err != nil {
		l.Error("dualwrite: span export app ID is not a valid UUID", "app_id", appID, "error", err)
		return tracingv3.Span{}, false
	}
	fnUUID, err := parseOptionalUUID(functionID)
	if err != nil {
		l.Error("dualwrite: span export function ID is not a valid UUID", "function_id", functionID, "error", err)
		return tracingv3.Span{}, false
	}

	attrsByt, err := json.Marshal(attrs)
	if err != nil {
		l.Error("dualwrite: failed to marshal span attributes", "span_id", spanID, "trace_id", traceID, "error", err)
		return tracingv3.Span{}, false
	}
	// Split once here, so readers take output/error as stored rather than
	// each unwrapping the envelope.
	data, errVal, _ := cqrs.SplitSpanOutputEnvelope(anyToJSONBytes(output))
	s = tracingv3.Span{
		SpanID:       spanID,
		TraceID:      traceID,
		ParentSpanID: parentID,
		Name:         span.Name(),
		StartTime:    span.StartTime().Round(0), // strip monotonic clock reading, as dbExporter does
		EndTime:      span.EndTime().Round(0),
		RunID:        rid,
		RunQueuedAt:  rid.Timestamp(),
		AccountID:    acctUUID,
		EnvID:        envUUID,
		AppID:        appUUID,
		AppName:      appName,
		FunctionID:   fnUUID,
		FunctionSlug: functionSlug,
		Attributes:   json.RawMessage(attrsByt),
		Output:       data,
		Error:        errVal,
		Input:        anyToJSONBytes(input),
	}

	return s, true
}

func parseOptionalUUID(s string) (uuid.UUID, error) {
	if s == "" {
		return uuid.Nil, nil
	}
	return uuid.Parse(s)
}

// anyToJSONBytes converts a value to []byte for storage in a JSON column,
// the same rule pkg/tracing/tracer_sqlc.go's dbExporter uses for its
// output/input columns: strings and byte slices are used directly to avoid
// double-encoding; other types are JSON-marshaled.
func anyToJSONBytes(v any) []byte {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case string:
		if val == "" {
			return nil
		}
		return []byte(val)
	case []byte:
		if len(val) == 0 {
			return nil
		}
		return val
	default:
		byt, _ := json.Marshal(val)
		return byt
	}
}

// safeMetadata returns a pointer to a copy of md with its Config's internal
// lock initialized. pkg/tracing's executionProcessor.OnStart unconditionally
// calls md.Config.DebugRunID()/DebugSessionID() for any span with Metadata
// set, both of which lock a *sync.RWMutex that's nil until sv2.InitConfig
// has run (true for state loaded through the normal store path, but this
// package must never crash the executor's critical path over a caller that
// built Metadata some other way — see listener_test.go, which does). Always
// use this instead of &md when building CreateSpanOptions.Metadata.
func safeMetadata(md sv2.Metadata) *sv2.Metadata {
	sv2.InitConfig(&md.Config)
	return &md
}

// runsInsertSQL is the INSERT that promotes run-level spans (
// runsMaterializingSpanNames) from source into inngest.runs. source holds
// rows shaped exactly like inngest.run_trace_spans (same column types,
// bucket_at included). DuckDBInserter.InsertSpans points it at its staged
// copy of the batch (see spanBatchTable), so it only ever sees the batch's
// own spans and never scans the lake.
func runsInsertSQL(source string) string {
	return `INSERT INTO inngest.runs
SELECT
  account_id,
  env_id,
  run_id,
  run_queued_at AS queued_at,
  -- Every run span carries the run's scheduled_at from its run state,
  -- except for state written before scheduled_at was recorded: those fall
  -- back to queued_at.
  COALESCE(make_timestamp_ms(TRY_CAST(attributes->>'$."_inngest.scheduled_at"' AS BIGINT)), run_queued_at) AS scheduled_at,
  make_timestamp_ms(TRY_CAST(attributes->>'$."_inngest.started_at"' AS BIGINT)) AS started_at,
  make_timestamp_ms(TRY_CAST(attributes->>'$."_inngest.ended_at"' AS BIGINT)) AS ended_at,
  app_id,
  app_name,
  function_id,
  function_slug,
  attributes->>'$."_inngest.dynamic.status"' AS status,
  attributes,
  input AS inputs,
  output,
  error,
  -- Lists are [] (never NULL) when the attribute is missing, as the
  -- ClickHouse buffer stores them, so a run reads the same in either tier.
  -- The lists are read as JSON (->), which casts to a LIST/STRUCT list
  -- element-wise; ->>'s text would go through list-literal parsing instead.
  COALESCE(TRY_CAST(attributes->'$."_inngest.event.ids"' AS VARCHAR[]), []::VARCHAR[]) AS event_ids,
  COALESCE(TRY_CAST(attributes->'$."_inngest.event.sessions"' AS STRUCT(key VARCHAR, id VARCHAR)[]), []::STRUCT(key VARCHAR, id VARCHAR)[]) AS sessions,
  attributes->>'$."_inngest.defer.parent_fn_slug"' IS NOT NULL AS is_deferred,
  attributes->>'$."_inngest.defer.parent_fn_slug"' AS defer_parent_fn_slug,
  COALESCE(TRY_CAST(attributes->'$."_inngest.defer.parent_run_ids"' AS VARCHAR[]), []::VARCHAR[]) AS defer_parent_run_ids,
  trace_id,
  bucket_at
FROM ` + source + `
WHERE name IN ('executor.run', 'executor.run.queued', 'executor.run.started');`
}
