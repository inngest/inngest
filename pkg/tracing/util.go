package tracing

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/exechttp"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/headers"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/inngest/inngest/pkg/util/aigateway"
	"github.com/oklog/ulid/v2"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func FunctionAttrs(f *inngest.Function) *meta.SerializableAttrs {
	rawAttrs := meta.NewAttrSet()

	urlString := f.URI().String()
	meta.AddAttr(rawAttrs, meta.Attrs.RequestURL, &urlString)

	return rawAttrs
}

func ResumeAttrs(p *state.Pause, r *execution.ResumeRequest) *meta.SerializableAttrs {
	rawAttrs := meta.NewAttrSet()
	status := enums.StepStatusCompleted

	if p != nil {
		meta.AddAttr(rawAttrs, meta.Attrs.RunID, &p.Identifier.RunID)
	}

	if r != nil {
		meta.AddAttr(rawAttrs, meta.Attrs.StepWaitExpired, &r.IsTimeout)

		if r.With != nil {
			if marshalledData, err := json.Marshal(r.With); err == nil {
				// TODO For waitForEvent, this is not the entire event, as
				// it's not coming back keyed. We can account for this here.
				marshalledDataString := string(marshalledData)
				meta.AddAttr(rawAttrs, meta.Attrs.StepOutput, &marshalledDataString)
			} else {
				rawAttrs.AddErr(fmt.Errorf("failed to marshal resume data: %w", err))
			}
		}

		if r.HasError() {
			status = enums.StepStatusErrored
		}

		if p != nil {
			if p.IsInvoke() {
				meta.AddAttr(rawAttrs, meta.Attrs.StepInvokeFinishEventID, r.EventID)
				meta.AddAttr(rawAttrs, meta.Attrs.StepInvokeRunID, r.RunID)
			} else if p.IsWaitForEvent() {
				meta.AddAttr(rawAttrs, meta.Attrs.StepWaitForEventMatchedID, r.EventID)
			}
		}
	}

	meta.AddAttr(rawAttrs, meta.Attrs.DynamicStatus, &status)

	return rawAttrs
}

// DriverResponseOutputAttrs extracts output-related attributes from the given `DriverResponse`.
// This is used for extracting output details for non-step spans like finalization or network/top-level
// function error spans.
func DriverResponseOutputAttrs(resp *state.DriverResponse) *meta.SerializableAttrs {
	rawAttrs := meta.NewAttrSet()

	if resp == nil {
		return rawAttrs
	}

	fnOutput, err := resp.GetTraceFunctionOutput()
	if err != nil {
		rawAttrs.AddErr(fmt.Errorf("failed to get function output: %w", err))
	} else if fnOutput != "" {
		isFunctionOutput := true
		meta.AddAttr(rawAttrs, meta.Attrs.IsFunctionOutput, &isFunctionOutput)
		meta.AddAttr(rawAttrs, meta.Attrs.StepOutput, &fnOutput)
	}

	if resp.Retryable() {
		meta.AddAttr(rawAttrs, meta.Attrs.Retryable, new(true))
	}

	size := resp.OutputSize
	if size == 0 && fnOutput != "" {
		size = len(fnOutput)
	}

	meta.AddAttr(rawAttrs, meta.Attrs.ResponseOutputSize, &size)

	return rawAttrs
}

// ExecutionDriverResponseAttrs records the SDK request without copying output
// from the step or non-step spans that describe the work it performed.
func ExecutionDriverResponseAttrs(resp *state.DriverResponse) *meta.SerializableAttrs {
	attrs := DriverResponseMetadataAttrs(resp)
	// The trace renderer uses request metadata to group attempts and hide
	// discovery requests, even when another span owns the output.
	if resp.IsDiscoveryResponse() && !resp.IsGatewayRequest() {
		meta.AddAttr(attrs, meta.Attrs.DropSpan, new(true))
	}
	if resp.IsFunctionResult() {
		meta.AddAttr(attrs, meta.Attrs.IsFunctionOutput, new(true))
	}
	if op := resp.TraceVisibleStepExecution(); op != nil {
		attrs = attrs.Merge(generatorAttrs(op, false))
	}
	if resp.Retryable() {
		meta.AddAttr(attrs, meta.Attrs.Retryable, new(true))
	}
	return attrs
}

// DriverResponseMetadataAttrs records response metadata shared by request and run spans.
func DriverResponseMetadataAttrs(resp *state.DriverResponse) *meta.SerializableAttrs {
	rawAttrs := meta.NewAttrSet()
	redactedHeaders := headers.Compact(headers.Redact(resp.Header))

	meta.AddAttr(rawAttrs, meta.Attrs.ResponseHeaders, &redactedHeaders)
	meta.AddAttr(rawAttrs, meta.Attrs.ResponseStatusCode, &resp.StatusCode)

	// Keep the full list of reported operations, including discovery responses.
	steps := make(meta.ResponseOps, len(resp.Generator))
	for n, s := range resp.Generator {
		steps[n] = meta.ResponseOp{
			Op:   s.Op,
			ID:   s.ID,
			Name: s.Name,
		}
	}
	meta.AddAttr(rawAttrs, meta.Attrs.ResponseSteps, &steps)

	return rawAttrs
}

func GeneratorAttrs(op *state.GeneratorOpcode) *meta.SerializableAttrs {
	return generatorAttrs(op, true)
}

func generatorAttrs(op *state.GeneratorOpcode, includeOutput bool) *meta.SerializableAttrs {
	// Generic attributes for all steps
	stepName := op.UserDefinedName()
	rawAttrs := meta.NewAttrSet(
		meta.Attr(meta.Attrs.StepID, &op.ID),
		meta.Attr(meta.Attrs.StepOp, &op.Op),
		meta.Attr(meta.Attrs.StepName, &stepName),
	)

	var opts state.GenericOpts
	if err := opts.UnmarshalAny(op.Opts); err == nil {
		if opts.StackLine != "" {
			meta.AddAttr(rawAttrs, meta.Attrs.StepCodeLocation, &opts.StackLine)
		}
		if len(opts.Span.Value) > 0 {
			meta.AddAttr(rawAttrs, meta.Attrs.StepSpanPath, &opts.Span.Value)
		}
		if opts.Origin.Value != "" {
			meta.AddAttr(rawAttrs, meta.Attrs.StepOrigin, &opts.Origin.Value)
		}
	}

	// Always try to capture input
	if input, err := op.Input(); err == nil {
		meta.AddAttrIfUnset(rawAttrs, meta.Attrs.StepInput, &input)
	} else {
		rawAttrs.AddErr(fmt.Errorf("failed to get step input: %w", err))
	}

	if op.Userland != nil {
		meta.AddAttr(rawAttrs, meta.Attrs.StepUserlandID, &op.Userland.ID)
		meta.AddAttr(rawAttrs, meta.Attrs.StepUserlandIndex, &op.Userland.Index)
	}

	if stepType := op.StepType(); stepType != enums.StepTypeUnknown {
		meta.AddAttr(rawAttrs, meta.Attrs.StepType, &stepType)
	}

	switch op.Op {
	case enums.OpcodeAIGateway:
		{
			if req, err := op.AIGatewayOpts(); err == nil {
				if parsed, err := aigateway.ParseInput(req); err == nil {
					meta.AddAttr(rawAttrs, meta.Attrs.AIRequestMetadata, &parsed)
				} else {
					rawAttrs.AddErr(fmt.Errorf("failed to parse AI gateway input: %w", err))
				}
			}
		}

	case enums.OpcodeGateway:
		{
			// TODO
		}

	case enums.OpcodeInvokeFunction:
		{
			if opts, err := op.InvokeFunctionOpts(); err == nil {
				meta.AddAttr(rawAttrs, meta.Attrs.StepInvokeFunctionID, &opts.FunctionID)

				// opts.Payload is explicitly allowed to be nil —
				// InvokeFunctionOpts.Validate() treats a nil Payload as
				// valid, not an error — so it must be nil-checked before
				// dereferencing .ID.
				if opts.Payload != nil {
					if id, err := ulid.Parse(opts.Payload.ID); err == nil {
						meta.AddAttr(rawAttrs, meta.Attrs.StepInvokeTriggerEventID, &id)
					}
				}

				if expiry, err := opts.Expires(); err == nil {
					meta.AddAttr(rawAttrs, meta.Attrs.StepWaitExpiry, &expiry)
				}
			} else {
				rawAttrs.AddErr(fmt.Errorf("failed to get invoke function opts: %w", err))
			}
		}

	case enums.OpcodeSleep:
		{
			now := time.Now()
			meta.AddAttr(rawAttrs, meta.Attrs.StartedAt, &now)
			if dur, err := op.SleepDuration(); err == nil {
				meta.AddAttr(rawAttrs, meta.Attrs.StepSleepDuration, &dur)
			} else {
				rawAttrs.AddErr(fmt.Errorf("failed to get sleep duration: %w", err))
			}
		}

	case enums.OpcodeStep, enums.OpcodeStepRun, enums.OpcodeStepError, enums.OpcodeStepFailed:
		{
			if includeOutput {
				if output, err := op.Output(); err == nil {
					meta.AddAttr(rawAttrs, meta.Attrs.StepOutput, &output)
				} else {
					rawAttrs.AddErr(fmt.Errorf("failed to get step output: %w", err))
				}
			}

			// Run type (sub-types of step.run)
			if typ := op.RunType(); typ != "" {
				meta.AddAttr(rawAttrs, meta.Attrs.StepRunType, &typ)
			}

			// Set status if we've encountered an error
			if op.Error != nil {
				status := enums.StepStatusErrored
				meta.AddAttr(rawAttrs, meta.Attrs.DynamicStatus, &status)
			}
		}

	case enums.OpcodeStepPlanned:
		{
			// Nothing yet (there are defaults above)
			status := enums.StepStatusQueued
			meta.AddAttr(rawAttrs, meta.Attrs.DynamicStatus, &status)
		}

	case enums.OpcodeWaitForEvent:
		{
			if opts, err := op.WaitForEventOpts(); err == nil {
				meta.AddAttr(rawAttrs, meta.Attrs.StepWaitForEventName, &opts.Event)

				if expiry, err := opts.Expires(); err == nil {
					meta.AddAttr(rawAttrs, meta.Attrs.StepWaitExpiry, &expiry)
				} else {
					rawAttrs.AddErr(fmt.Errorf("failed to get wait for event expiry: %w", err))
				}

				if opts.If != nil && *opts.If != "" {
					meta.AddAttr(rawAttrs, meta.Attrs.StepWaitForEventIf, opts.If)
				}
			} else {
				rawAttrs.AddErr(fmt.Errorf("failed to get wait for event opts: %w", err))
			}
		}
	case enums.OpcodeWaitForSignal:
		{
			if opts, err := op.SignalOpts(); err == nil {
				meta.AddAttr(rawAttrs, meta.Attrs.StepSignalName, &opts.Signal)

				if expiry, err := opts.Expires(); err == nil {
					meta.AddAttr(rawAttrs, meta.Attrs.StepWaitExpiry, &expiry)
				} else {
					rawAttrs.AddErr(fmt.Errorf("failed to get wait for signal expiry: %w", err))
				}
			} else {
				rawAttrs.AddErr(fmt.Errorf("failed to get wait for signal opts: %w", err))
			}
		}
	}

	return rawAttrs
}

func GatewayResponseAttrs(resp *exechttp.Response, userErr *state.UserError, op state.GeneratorOpcode, rawAiResponseBody []byte) *meta.SerializableAttrs {
	now := time.Now()

	rawAttrs := meta.NewAttrSet(
		meta.Attr(meta.Attrs.EndedAt, &now),
	)

	if resp != nil {
		meta.AddAttr(rawAttrs, meta.Attrs.StepGatewayResponseStatusCode, &resp.StatusCode)

		contentLengthStr := resp.Header.Get("Content-Length")
		if contentLengthStr != "" {
			if parsed, err := strconv.ParseInt(contentLengthStr, 10, 64); err == nil {
				parsedInt := int(parsed)
				meta.AddAttr(rawAttrs, meta.Attrs.StepGatewayResponseOutputSizeBytes, &parsedInt)
			} else {
				rawAttrs.AddErr(fmt.Errorf("failed to parse gateway response content length: %w", err))
			}
		}
	}

	if userErr != nil {
		status := enums.StepStatusErrored
		meta.AddAttr(rawAttrs, meta.Attrs.DynamicStatus, &status)

		if userErrByt, err := json.Marshal(userErr); err == nil {
			output := string(userErrByt)
			meta.AddAttr(rawAttrs, meta.Attrs.StepOutput, &output)
		} else {
			rawAttrs.AddErr(fmt.Errorf("failed to marshal user error: %w", err))
		}
	} else {
		status := enums.StepStatusCompleted
		meta.AddAttr(rawAttrs, meta.Attrs.DynamicStatus, &status)

		// Always try capture output
		output, err := op.Output()
		if err == nil {
			meta.AddAttr(rawAttrs, meta.Attrs.StepOutput, &output)
		} else {
			rawAttrs.AddErr(fmt.Errorf("failed to get step output in gateway response attrs: %w", err))
		}
	}

	if op.Op == enums.OpcodeAIGateway && rawAiResponseBody != nil {
		if req, err := op.AIGatewayOpts(); err == nil {
			if parsed, err := aigateway.ParseOutput(req.Format, rawAiResponseBody); err == nil {
				meta.AddAttr(rawAttrs, meta.Attrs.AIResponseMetadata, &parsed)
			} else {
				rawAttrs.AddErr(fmt.Errorf("failed to parse AI gateway output: %w", err))
			}
		} else {
			rawAttrs.AddErr(fmt.Errorf("failed to get AI gateway opts: %w", err))
		}
	}

	return rawAttrs
}

func SpanRefFromQueueItem(i *queue.Item) *meta.SpanReference {
	if i == nil || i.Metadata == nil {
		return nil
	}

	if carrier, ok := i.Metadata[meta.PropagationKey]; ok {
		var out meta.SpanReference
		if err := json.Unmarshal([]byte(carrier.(string)), &out); err == nil {
			return &out
		}
	}

	return nil
}

func SpanRefFromPause(p *state.Pause) *meta.SpanReference {
	if p == nil || p.Metadata == nil {
		return nil
	}

	if carrier, ok := p.Metadata[meta.PropagationKey]; ok {
		var out meta.SpanReference
		if err := json.Unmarshal([]byte(carrier.(string)), &out); err == nil {
			return &out
		}
	}

	return nil
}

// RunSpanRefFromMetadata creates a new span DIRECTLY under the root run.
// TODO: Everywhere this is used, we're creating a step span directly under the
// run. When supporting userland spans anywhere, this method must be deprecated
// and all calls should instead use something that fetches which span (run or
// _userland_) this step should be under.
//
// A single exception is maybe the very first execution, but also with that we
// should have the run span inside the queue item's metadata.
func RunSpanRefFromMetadata(md *statev2.Metadata) *meta.SpanReference {
	if md == nil {
		return nil
	}

	if sr := md.Config.RootSpanFromConfig(); sr != nil {
		return sr
	}

	// This uses deterministic span IDs based off of the reference.
	cfg := DeterministicSpanConfig(md.ID.RunID[:])
	return &meta.SpanReference{
		DynamicSpanID: cfg.SpanID.String(),
		// NOTE: This is ALWAYS the root, so the prefix and suffix of 00 is fine.
		DynamicSpanTraceParent: fmt.Sprintf("00-%s-0000000000000000-00", cfg.TraceID.String()),
		TraceParent:            fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), cfg.SpanID.String()),
	}
}

// FinalizedStepDynamicSeed returns the deterministic seed used to derive an
// executor.step row's dynamic_span_id for a finalized step.
func FinalizedStepDynamicSeed(stepID string) []byte {
	return []byte(stepID)
}

func FinalizedStepSpanRefFromMetadataAndStepID(md *statev2.Metadata, stepID string) *meta.SpanReference {
	if md == nil {
		return nil
	}

	cfg := DeterministicSpanConfig(md.ID.RunID[:])
	stepSpanID := DeterministicSpanConfig(FinalizedStepDynamicSeed(stepID)).SpanID
	return &meta.SpanReference{
		DynamicSpanID:          stepSpanID.String(),
		DynamicSpanTraceParent: fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), cfg.SpanID.String()),
		TraceParent:            fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), stepSpanID.String()),
	}
}

// RetryStepDynamicSeed returns the deterministic seed used to derive an
// executor.step row's dynamic_span_id for a retry attempt.
func RetryStepDynamicSeed(stepID string, attempt int) []byte {
	return fmt.Appendf(nil, "%s:%d", stepID, attempt)
}

func RetryStepSpanRefFromMetadataAndStepID(md *statev2.Metadata, stepID string, attempt int) *meta.SpanReference {
	if md == nil {
		return nil
	}

	cfg := DeterministicSpanConfig(md.ID.RunID[:])
	stepSpanID := DeterministicSpanConfig(RetryStepDynamicSeed(stepID, attempt)).SpanID
	return &meta.SpanReference{
		DynamicSpanID:          stepSpanID.String(),
		DynamicSpanTraceParent: fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), cfg.SpanID.String()),
		TraceParent:            fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), stepSpanID.String()),
	}
}

// NonStepDynamicSeed returns the deterministic seed used to derive a dynamic span ID for non-step spans
// execution (previously called Finalization).
func NonStepDynamicSeed(item queue.Item) []byte {
	return fmt.Appendf(nil, "nonstep:%s:%d", item.GroupID, item.Attempt)
}

// SleepStepDynamicSeed derives the dynamic_span_id seed for a sleep step's
// own span.
func SleepStepDynamicSeed(stepID string) []byte {
	return fmt.Appendf(nil, "sleep-step:%s", stepID)
}

// SleepDiscoveryDynamicSeed derives the dynamic_span_id seed for the
// post-sleep discovery placeholder span.
func SleepDiscoveryDynamicSeed(stepID string) []byte {
	return fmt.Appendf(nil, "sleep-discovery:%s", stepID)
}

// SleepStepSpanRef reconstructs the SpanReference for a sleep step's own span
func SleepStepSpanRef(runID ulid.ULID, stepID string) *meta.SpanReference {
	cfg := DeterministicSpanConfig(runID[:])
	stepSpanID := DeterministicSpanConfig(SleepStepDynamicSeed(stepID)).SpanID
	return &meta.SpanReference{
		DynamicSpanID:          stepSpanID.String(),
		DynamicSpanTraceParent: fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), cfg.SpanID.String()),
		TraceParent:            fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), stepSpanID.String()),
	}
}

// SleepDiscoverySpanRef reconstructs the SpanReference for the post-sleep
// discovery placeholder span.
func SleepDiscoverySpanRef(runID ulid.ULID, stepID string) *meta.SpanReference {
	cfg := DeterministicSpanConfig(runID[:])
	spanID := DeterministicSpanConfig(SleepDiscoveryDynamicSeed(stepID)).SpanID
	return &meta.SpanReference{
		DynamicSpanID:          spanID.String(),
		DynamicSpanTraceParent: fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), cfg.SpanID.String()),
		TraceParent:            fmt.Sprintf("00-%s-%s-00", cfg.TraceID.String(), spanID.String()),
	}
}

// SleepStepSpanRefResolve returns the sleep step's span ref for a resumed
// sleep item. Legacy items carry the ref in item.Metadata[PropagationKey];
// new items have it reconstructed deterministically and rehydrated
// (along with the "discovery" ref) into item.Metadata so
// downstream reads work uniformly. Returns nil if neither path is available.
func SleepStepSpanRefResolve(item *queue.Item, runID ulid.ULID) *meta.SpanReference {
	if ref := SpanRefFromQueueItem(item); ref != nil {
		return ref
	}
	payload, ok := item.Payload.(queue.PayloadEdge)
	if !ok || payload.Edge.Outgoing == "" {
		return nil
	}
	ref := SleepStepSpanRef(runID, payload.Edge.Outgoing)
	if ref == nil {
		return nil
	}
	if item.Metadata == nil {
		item.Metadata = map[string]any{}
	}
	if byt, err := json.Marshal(ref); err == nil {
		item.Metadata[meta.PropagationKey] = string(byt)
	}
	if disc := SleepDiscoverySpanRef(runID, payload.Edge.Outgoing); disc != nil {
		if byt, err := json.Marshal(disc); err == nil {
			item.Metadata["discovery"] = string(byt)
		}
	}
	return ref
}

// DeferSpanSeed returns the deterministic seed used to identify the
// executor.defer span.
func DeferSpanSeed(parentRunID ulid.ULID, hashedDeferID string) []byte {
	// "defer-span:" prefix namespaces the seed to prevent collisions with other
	// `(perent, hashedID)` derived seeds.
	return fmt.Appendf(nil, "defer-span:%s:%s", parentRunID, hashedDeferID)
}

// DeferSpanRef returns the deterministic SpanReference for the executor.defer
// span on the parent run. This span is used to store defer metadata, like
// status and child run ID.
func DeferSpanRef(parentRunID ulid.ULID, hashedID string) *meta.SpanReference {
	parentCfg := DeterministicSpanConfig(parentRunID[:])
	deferSpanID := DeterministicSpanConfig(DeferSpanSeed(parentRunID, hashedID)).SpanID.String()
	return &meta.SpanReference{
		DynamicSpanID:          deferSpanID,
		DynamicSpanTraceParent: fmt.Sprintf("00-%s-%s-00", parentCfg.TraceID.String(), parentCfg.SpanID.String()),
		TraceParent:            fmt.Sprintf("00-%s-%s-00", parentCfg.TraceID.String(), deferSpanID),
	}
}

// SpanContextFromMetadata builds a trace.SpanContext from a SpanReference's
// W3C traceparent/tracestate. Exported for pkg/tracing/v3, a second
// TracerProvider implementation that can't reach this package's other
// unexported helpers — see its doc comment.
func SpanContextFromMetadata(m *meta.SpanReference) trace.SpanContext {
	if m == nil {
		return trace.SpanContext{}
	}

	carrier := propagation.MapCarrier{
		"traceparent": m.TraceParent,
		"tracestate":  m.TraceState,
	}

	ctx := propagation.TraceContext{}.Extract(context.Background(), carrier)
	sc := trace.SpanContextFromContext(ctx)

	return sc
}
