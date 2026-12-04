package execution

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/inngest/inngest/pkg/tracing/metadata"
	"github.com/oklog/ulid/v2"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// SyncLifecycleListener listens to the same run/step lifecycle events as
// LifecycleListener, plus event ingestion, but is invoked synchronously
// (inline, not via a spawned goroutine) by the executor and event-ingestion
// path. Implementations MUST NOT block: no I/O, no locking, no flush logic in
// any hook body — a slow implementation here adds latency directly to the
// execution/ingestion critical path.
//
// Callers MUST fan out to every registered listener through
// SafelyInvokeSyncListeners rather than looping and calling a hook directly:
// a panicking implementation must never crash the execution, checkpointing,
// defer-handling, or OTLP-ingestion path that happened to be dispatching to
// it, and must never stop later listeners in the same fan-out from running.
//
// Registration is static: listeners are supplied once, at construction, and
// there is deliberately no post-construction mutator anywhere (no
// AddSyncLifecycleListener counterpart to Executor.AddLifecycleListener).
// A listener observes only part of a run's lifecycle unless it reaches every
// dispatcher, so a composition root builds one shared slice and passes that
// same slice to all four construction sites:
//
//   - executor.WithSyncLifecycleListeners (run/step lifecycle, defers,
//     executor-created metadata)
//   - runner.WithSyncLifecycleListeners (event ingestion)
//   - apiv1.Opts.SyncLifecycleListeners (AddRunMetadata, OTLP userland spans
//     and their extracted metadata)
//   - checkpoint.Opts.SyncLifecycleListeners (checkpointed steps, defers and
//     metadata; the API forwards its own slice here)
//
// Lifecycle ownership follows the same rule: whichever composition root
// builds the slice owns starting and shutting its listeners down, exactly
// once. This interface intentionally carries no Close/shutdown hook, so a
// listener needing one exposes it on its concrete type for that owner to
// call.
var _ SyncLifecycleListener = (*NoopSyncLifecycleListener)(nil)

// SafelyInvokeSyncListeners calls fn once for each listener in ls -- a
// single SyncLifecycleListener hook invocation -- recovering from any panic
// instead of letting it propagate into the caller's critical path or stop
// the fan-out partway through. hook names the hook being invoked, for the
// log line. See the SyncLifecycleListener doc comment: every call site
// fanning out to SyncLifecycleListeners MUST go through this.
func SafelyInvokeSyncListeners(ctx context.Context, log logger.Logger, ls []SyncLifecycleListener, hook string, fn func(SyncLifecycleListener)) {
	for _, l := range ls {
		invokeSyncListener(ctx, log, hook, l, fn)
	}
}

func invokeSyncListener(ctx context.Context, log logger.Logger, hook string, l SyncLifecycleListener, fn func(SyncLifecycleListener)) {
	defer func() {
		if r := recover(); r != nil {
			log.ErrorContext(
				ctx,
				"panic in sync lifecycle listener",
				"hook", hook,
				"error", r,
				"stack", string(debug.Stack()),
			)
		}
	}()
	fn(l)
}

type SyncLifecycleListener interface {
	// OnFunctionScheduled is called synchronously when a new function is
	// initialized from an event or trigger.
	OnFunctionScheduled(
		context.Context,
		statev2.Metadata,
		queue.Item,
		[]json.RawMessage,
	)

	// OnFunctionStarted is called synchronously when the function starts.
	OnFunctionStarted(
		context.Context,
		statev2.Metadata,
		queue.Item,
		[]json.RawMessage,
	)

	// OnFunctionFinished is called synchronously when a function finishes,
	// successfully or with a permanent failure. now is the caller's own
	// "this just happened" timestamp (e.g. the executor's own clock), so
	// implementations never need to call time.Now() themselves and every
	// timestamp an implementation derives from this call is consistent with
	// the caller's.
	OnFunctionFinished(
		ctx context.Context,
		md statev2.Metadata,
		item queue.Item,
		fnEvents []json.RawMessage,
		resp statev1.DriverResponse,
		now time.Time,
	)

	// OnFunctionCancelled is called synchronously when a function is
	// cancelled. now is the caller's own "this just happened" timestamp —
	// see OnFunctionFinished.
	OnFunctionCancelled(
		ctx context.Context,
		md statev2.Metadata,
		cr CancelRequest,
		fnEvents []json.RawMessage,
		now time.Time,
	)

	// OnFunctionSkipped is called synchronously when a function run is
	// skipped (paused, draining, singleton, backlog size limit, etc). A
	// skipped run never reaches OnFunctionScheduled, so this is the only hook
	// it fires. now is the caller's own "this just happened" timestamp -- see
	// OnFunctionFinished.
	OnFunctionSkipped(
		ctx context.Context,
		md statev2.Metadata,
		s SkipState,
		now time.Time,
	)

	// OnStepScheduled is called synchronously when a new step is scheduled.
	// now is the caller's own "this just happened" timestamp — see
	// OnFunctionFinished.
	OnStepScheduled(
		ctx context.Context,
		md statev2.Metadata,
		item queue.Item,
		stepName *string,
		now time.Time,
	)

	// OnStepStarted is called synchronously when a step begins executing.
	OnStepStarted(
		ctx context.Context,
		md statev2.Metadata,
		item queue.Item,
		edge inngest.Edge,
		url string,
	)

	// OnStepFinished is called synchronously when a step finishes (success,
	// temporary error, or failure). now is the caller's own "this just
	// happened" timestamp — see OnFunctionFinished. reqStart is when the
	// request was sent, captured before dispatch — the real boundary for
	// how long this request took, rather than an implementation deriving it
	// by subtracting resp.Duration from now.
	OnStepFinished(
		ctx context.Context,
		md statev2.Metadata,
		item queue.Item,
		edge inngest.Edge,
		resp *statev1.DriverResponse,
		stepErr error,
		reqStart time.Time,
		now time.Time,
	)

	// OnStepRunFinished is called synchronously when a plain step.run step
	// (enums.OpcodeStep/OpcodeStepRun) finishes successfully — the
	// GeneratorOpcode carries the step's own output. Unlike OnStepFinished
	// (called once per SDK request, which may cover several opcodes at
	// once, or none), this fires once per individual step. now is the
	// caller's own "this just happened" timestamp — see OnFunctionFinished.
	OnStepRunFinished(
		ctx context.Context,
		md statev2.Metadata,
		item queue.Item,
		edge inngest.Edge,
		gen statev1.GeneratorOpcode,
		now time.Time,
	)

	// OnStepRunFailed is called synchronously when a plain step.run step
	// (enums.OpcodeStepError/OpcodeStepFailed) errors or fails — the
	// counterpart to OnStepRunFinished for the non-success outcomes it
	// explicitly excludes. status is enums.StepStatusErrored when the step
	// will be retried (a non-final OpcodeStepError) or enums.StepStatusFailed
	// once no attempts remain, matching executor.emitStepSpan's own status
	// switch for these opcodes. attempt is the zero-indexed attempt number
	// this failure occurred on (runCtx.AttemptCount(), i.e. queue.Item's
	// Attempt) — used for both the span's step.attempt
	// attribute and, when status is Errored, to compute a per-attempt span
	// identity (see tracing.RetryStepDynamicSeed) distinct from the step's
	// eventual finalized span. now is the caller's own "this just happened"
	// timestamp — see OnFunctionFinished.
	OnStepRunFailed(
		ctx context.Context,
		md statev2.Metadata,
		item queue.Item,
		edge inngest.Edge,
		gen statev1.GeneratorOpcode,
		status enums.StepStatus,
		attempt int,
		now time.Time,
	)

	// OnStepGatewayRequestFinished is called synchronously when a step's
	// offloaded request finishes, successfully or not. status is Completed on
	// success, Errored when the error will be retried, and Failed once no
	// attempts remain, matching executor.emitStepSpan's status switch.
	// attempt is the zero-indexed attempt number (runCtx.AttemptCount()),
	// used for step.attempt and (when status is Errored) to compute a
	// per-attempt span identity (see tracing.RetryStepDynamicSeed). now is
	// the caller's own "this just happened" timestamp — see
	// OnFunctionFinished.
	OnStepGatewayRequestFinished(
		ctx context.Context,
		md statev2.Metadata,
		item queue.Item,
		edge inngest.Edge,
		gen statev1.GeneratorOpcode,
		resp *http.Response,
		userErr *statev1.UserError,
		status enums.StepStatus,
		attempt int,
		now time.Time,
	)

	// OnSleep is called synchronously when a sleep step is scheduled. The
	// statev1.GeneratorOpcode contains the sleep details. now is the
	// caller's own "this just happened" timestamp — see OnFunctionFinished
	// — distinct from until, the time the step is sleeping to.
	OnSleep(
		ctx context.Context,
		md statev2.Metadata,
		item queue.Item,
		gen statev1.GeneratorOpcode,
		until time.Time, // Sleeping until this time.
		now time.Time,
	)

	// OnWaitForEvent is called synchronously when a wait for event step is
	// scheduled. The statev1.GeneratorOpcode contains the wait for event
	// details.
	OnWaitForEvent(
		context.Context,
		statev2.Metadata,
		queue.Item,
		statev1.GeneratorOpcode,
		statev1.Pause,
	)

	// OnWaitForEventResumed is called synchronously when a function is
	// resumed from waiting for an event. now is the caller's own "this just
	// happened" timestamp — see OnFunctionFinished.
	OnWaitForEventResumed(
		context.Context,
		statev2.Metadata,
		statev1.Pause,
		ResumeRequest,
		time.Time,
	)

	// OnWaitForSignal is called synchronously when a wait for signal step is
	// scheduled. The statev1.GeneratorOpcode contains the wait for signal
	// details.
	OnWaitForSignal(
		context.Context,
		statev2.Metadata,
		queue.Item,
		statev1.GeneratorOpcode,
		statev1.Pause,
	)

	// OnWaitForSignalResumed is called synchronously when a function is
	// resumed from waiting for a signal. now is the caller's own "this just
	// happened" timestamp — see OnFunctionFinished.
	OnWaitForSignalResumed(
		context.Context,
		statev2.Metadata,
		statev1.Pause,
		ResumeRequest,
		time.Time,
	)

	// OnInvokeFunction is called synchronously when a function is invoked
	// from a step.
	OnInvokeFunction(
		context.Context,
		statev2.Metadata,
		queue.Item,
		statev1.GeneratorOpcode,
		event.Event,
	)

	// OnInvokeFunctionResumed is called synchronously when a function is
	// resumed from an invoke function step, either because the invoked
	// function completed or because the step timed out while waiting. now
	// is the caller's own "this just happened" timestamp — see
	// OnFunctionFinished.
	OnInvokeFunctionResumed(
		context.Context,
		statev2.Metadata,
		statev1.Pause,
		ResumeRequest,
		time.Time,
	)

	// OnEventReceived is called synchronously at the point an event is
	// durably created, regardless of whether (or how many times) it matches
	// a function. There is no equivalent hook on EventLifecycleListener,
	// whose hooks describe per-match scheduling decisions instead.
	OnEventReceived(context.Context, event.TrackedEvent)

	// OnDeferAdd is called synchronously when a run's OpcodeDeferAdd is
	// accepted (d.ScheduleStatus == enums.DeferStatusAfterRun) or
	// soft-rejected with its rejection persisted (d.ScheduleStatus ==
	// enums.DeferStatusRejected) -- never for a per_run_count rejection,
	// which persists nothing (see pkg/execution/defers.SaveFromOp).
	// userlandID is the user-typed defer ID from the opcode, not part of
	// statev2.Defer itself. now is the caller's own "this just happened"
	// timestamp -- see OnFunctionFinished.
	OnDeferAdd(ctx context.Context, md statev2.Metadata, d statev2.Defer, userlandID string, now time.Time)

	// OnDeferAbort is called synchronously when a run's OpcodeDeferAbort
	// flips a previously-accepted defer to enums.DeferStatusAborted (see
	// pkg/execution/defers.AbortFromOp). fnSlug/userlandID are the same
	// values the original OnDeferAdd call for this hashedID carried (sourced
	// from the abort op's own DeferAbortOpts.FnSlug/Userland.ID, which the
	// SDK sends on every abort) -- implementations that re-emit rather than
	// partially update a row (e.g. pkg/execution/dualwrite, whose flat
	// run_trace_spans model has no partial-update) can use them to keep that
	// row fully self-describing. now is the caller's own "this just
	// happened" timestamp -- see OnFunctionFinished.
	OnDeferAbort(ctx context.Context, md statev2.Metadata, hashedID, fnSlug, userlandID string, now time.Time)

	// OnExtendedTraceSpan is called synchronously when a userland (extended-trace)
	// span is committed via OTLP ingestion
	// (pkg/api/apiv1/traces.go's commitSpan, POST /v1/traces/userland).
	// Unlike every other hook, there is no statev2.Metadata available at this
	// call site -- tenant/run identity comes from request auth plus a
	// function lookup, not executor state -- so identifiers are carried
	// individually on span instead. There is also no "now" parameter, unlike
	// every other hook: span already carries its own StartTime/EndTime (the
	// span is historical, reported after the fact via OTLP), so there's
	// nothing here that would need the caller's clock read.
	OnExtendedTraceSpan(ctx context.Context, span ExtendedTraceSpan)

	// OnMetadataEntry is called synchronously after a metadata span is
	// created -- from the executor (generator/experiment metadata) or the
	// REST API (AddRunMetadata, userland span metadata extraction; see
	// pkg/tracing.CreateMetadataSpanFromValues, the single chokepoint every
	// caller funnels through). Like OnExtendedTraceSpan, there is no
	// statev2.Metadata guaranteed at every call site (userland span metadata
	// extraction has none), so identifiers are carried individually, and
	// there is no "now" parameter since entry.CreatedAt already pins the
	// moment.
	OnMetadataEntry(ctx context.Context, entry MetadataEntry)
}

// MetadataEntry carries everything OnMetadataEntry needs to record one
// metadata emission -- unlike ExtendedTraceSpan, it isn't itself a span:
// dual-write never creates an OTel span for it (see
// dualwrite.listener.OnMetadataEntry), only a row in a standalone table.
// Parent is the run/step/request span this metadata annotates -- its own
// span ID (recoverable via tracing.SpanContextFromMetadata, the same helper
// the real TracerProvider uses) is the join key onto
// inngest.run_trace_spans.span_id. Op isn't carried here since every
// metadata write is a set (see pkg/tracing.CreateMetadataSpanFromValues), so
// each emission is the full value for its kind and readers can just collapse
// to the latest one per (run_id, span_id, kind).
type MetadataEntry struct {
	AccountID    uuid.UUID
	EnvID        uuid.UUID
	AppID        uuid.UUID
	AppName      string
	FunctionID   uuid.UUID
	FunctionSlug string
	RunID        ulid.ULID
	Parent     *meta.SpanReference
	Kind       metadata.Kind
	Scope      metadata.Scope
	Values     metadata.Values
	CreatedAt  time.Time

	// StepID/StepIndex/StepAttempt/StepType identify the step this metadata
	// belongs to, independently of Parent (which identifies the span this
	// metadata is attached to -- a request-scoped metadata span's Parent is
	// the request's execution span, not the step span, but it still belongs to
	// a step). All five are empty/nil for run-scoped metadata.
	//
	// StepID is the SDK-facing userland step ID (meta.Attrs.StepUserlandID),
	// falling back to the internal hashed ID (StepHashedID) when userland
	// isn't present -- not every opcode/SDK version populates it.
	StepID string
	// StepHashedID is always the internal hashed step ID (meta.Attrs.StepID),
	// the same identity used to join onto step spans, independently of
	// which value StepID above ends up holding.
	StepHashedID string
	StepIndex    *int
	StepAttempt  *int
	// StepType carries _inngest.step.type (e.g. "run", "groupExperiment") when
	// emitted for a step.
	StepType string
}

// ExtendedTraceSpan carries everything OnExtendedTraceSpan needs to record a
// userland (extended-trace) span. Every other hook derives its identifiers
// from a statev2.Metadata plus a queue.Item/GeneratorOpcode; neither exists
// at the OTLP ingestion call site, so this bundles the equivalent fields by
// hand. Parent is the traceref this span was created under -- its trace ID
// and span ID (the OTel parent span ID) are recoverable via
// tracing.SpanContextFromMetadata, the same helper the real TracerProvider
// uses.
type ExtendedTraceSpan struct {
	AccountID    uuid.UUID
	EnvID        uuid.UUID
	AppID        uuid.UUID
	AppName      string
	FunctionID   uuid.UUID
	FunctionSlug string
	RunID        ulid.ULID
	Parent       *meta.SpanReference
	SpanID       trace.SpanID
	Name         string
	StartTime    time.Time
	EndTime      time.Time
	// Attributes is the span's final, fully-merged attribute set (SDK/OTLP
	// attributes plus the inngest-added tenant/step attributes) -- the same
	// raw shape pkg/execution/dualwrite/tracing.go's spanExportRow reads off
	// a real sdktrace.ReadOnlySpan via span.Attributes().
	Attributes []attribute.KeyValue
}

// NoopSyncLifecycleListener does nothing. Embed this into a custom
// implementation to override only the hooks you need.
type NoopSyncLifecycleListener struct{}

func (NoopSyncLifecycleListener) OnFunctionScheduled(context.Context, statev2.Metadata, queue.Item, []json.RawMessage) {
}

func (NoopSyncLifecycleListener) OnFunctionStarted(context.Context, statev2.Metadata, queue.Item, []json.RawMessage) {
}

func (NoopSyncLifecycleListener) OnFunctionFinished(context.Context, statev2.Metadata, queue.Item, []json.RawMessage, statev1.DriverResponse, time.Time) {
}

func (NoopSyncLifecycleListener) OnFunctionCancelled(context.Context, statev2.Metadata, CancelRequest, []json.RawMessage, time.Time) {
}

func (NoopSyncLifecycleListener) OnFunctionSkipped(context.Context, statev2.Metadata, SkipState, time.Time) {
}

func (NoopSyncLifecycleListener) OnStepScheduled(context.Context, statev2.Metadata, queue.Item, *string, time.Time) {
}

func (NoopSyncLifecycleListener) OnStepStarted(context.Context, statev2.Metadata, queue.Item, inngest.Edge, string) {
}

func (NoopSyncLifecycleListener) OnStepFinished(context.Context, statev2.Metadata, queue.Item, inngest.Edge, *statev1.DriverResponse, error, time.Time, time.Time) {
}

func (NoopSyncLifecycleListener) OnStepRunFinished(context.Context, statev2.Metadata, queue.Item, inngest.Edge, statev1.GeneratorOpcode, time.Time) {
}

func (NoopSyncLifecycleListener) OnStepRunFailed(context.Context, statev2.Metadata, queue.Item, inngest.Edge, statev1.GeneratorOpcode, enums.StepStatus, int, time.Time) {
}

func (NoopSyncLifecycleListener) OnStepGatewayRequestFinished(context.Context, statev2.Metadata, queue.Item, inngest.Edge, statev1.GeneratorOpcode, *http.Response, *statev1.UserError, enums.StepStatus, int, time.Time) {
}

func (NoopSyncLifecycleListener) OnSleep(context.Context, statev2.Metadata, queue.Item, statev1.GeneratorOpcode, time.Time, time.Time) {
}

func (NoopSyncLifecycleListener) OnWaitForEvent(context.Context, statev2.Metadata, queue.Item, statev1.GeneratorOpcode, statev1.Pause) {
}

func (NoopSyncLifecycleListener) OnWaitForEventResumed(context.Context, statev2.Metadata, statev1.Pause, ResumeRequest, time.Time) {
}

func (NoopSyncLifecycleListener) OnWaitForSignal(context.Context, statev2.Metadata, queue.Item, statev1.GeneratorOpcode, statev1.Pause) {
}

func (NoopSyncLifecycleListener) OnWaitForSignalResumed(context.Context, statev2.Metadata, statev1.Pause, ResumeRequest, time.Time) {
}

func (NoopSyncLifecycleListener) OnInvokeFunction(context.Context, statev2.Metadata, queue.Item, statev1.GeneratorOpcode, event.Event) {
}

func (NoopSyncLifecycleListener) OnInvokeFunctionResumed(context.Context, statev2.Metadata, statev1.Pause, ResumeRequest, time.Time) {
}

func (NoopSyncLifecycleListener) OnEventReceived(context.Context, event.TrackedEvent) {}

func (NoopSyncLifecycleListener) OnDeferAdd(context.Context, statev2.Metadata, statev2.Defer, string, time.Time) {
}

func (NoopSyncLifecycleListener) OnDeferAbort(context.Context, statev2.Metadata, string, string, string, time.Time) {
}

func (NoopSyncLifecycleListener) OnExtendedTraceSpan(context.Context, ExtendedTraceSpan) {}

func (NoopSyncLifecycleListener) OnMetadataEntry(context.Context, MetadataEntry) {}
