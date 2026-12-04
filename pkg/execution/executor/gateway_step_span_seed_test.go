package executor

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/exechttp"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// opErrRunContext sets the opcode's error like runInstance does, which
// emitStepSpan reads to tell an errored gateway step from a successful one.
type opErrRunContext struct {
	gatewayRunContext
}

func (o *opErrRunContext) UpdateOpcodeError(op *statev1.GeneratorOpcode, err statev1.UserError) {
	op.Error = &err
}

// TestGatewayStepSpanSeed asserts that a gateway step error that will be
// retried gets a per-attempt step span, like OpcodeStepError does.  With the
// step's finalized seed every errored attempt writes the same span ID, so only
// the last attempt survives.
func TestGatewayStepSpanSeed(t *testing.T) {
	const stepID = "gw-1"

	gatewayOpts := json.RawMessage(`{"url":"https://example.com","method":"GET"}`)
	aiOpts := json.RawMessage(`{"url":"","format":"openai-chat","body":{}}`)

	tests := []struct {
		name        string
		op          enums.Opcode
		opts        json.RawMessage
		client      exechttp.RequestExecutor
		shouldRetry bool
		attempt     int
		wantSeed    []byte
	}{
		{
			name:        "gateway retryable error",
			op:          enums.OpcodeGateway,
			opts:        gatewayOpts,
			client:      &errHTTPClient{err: errors.New("dial timeout")},
			shouldRetry: true,
			attempt:     1,
			wantSeed:    tracing.RetryStepDynamicSeed(stepID, 1),
		},
		{
			name:        "gateway retryable error on a later attempt",
			op:          enums.OpcodeGateway,
			opts:        gatewayOpts,
			client:      &errHTTPClient{err: errors.New("dial timeout")},
			shouldRetry: true,
			attempt:     2,
			wantSeed:    tracing.RetryStepDynamicSeed(stepID, 2),
		},
		{
			name:        "gateway terminal failure",
			op:          enums.OpcodeGateway,
			opts:        gatewayOpts,
			client:      &errHTTPClient{err: errors.New("dial timeout")},
			shouldRetry: false,
			attempt:     3,
			wantSeed:    tracing.FinalizedStepDynamicSeed(stepID),
		},
		{
			name:        "gateway success",
			op:          enums.OpcodeGateway,
			opts:        gatewayOpts,
			client:      &errHTTPClient{statusCode: 200, body: []byte(`ok`)},
			shouldRetry: true,
			attempt:     0,
			wantSeed:    tracing.FinalizedStepDynamicSeed(stepID),
		},
		{
			name:        "ai gateway retryable error",
			op:          enums.OpcodeAIGateway,
			opts:        aiOpts,
			client:      &errHTTPClient{statusCode: 500, body: []byte(`fail`)},
			shouldRetry: true,
			attempt:     2,
			wantSeed:    tracing.RetryStepDynamicSeed(stepID, 2),
		},
		{
			name:        "ai gateway terminal failure",
			op:          enums.OpcodeAIGateway,
			opts:        aiOpts,
			client:      &errHTTPClient{statusCode: 500, body: []byte(`fail`)},
			shouldRetry: false,
			attempt:     3,
			wantSeed:    tracing.FinalizedStepDynamicSeed(stepID),
		},
		{
			name:        "ai gateway success",
			op:          enums.OpcodeAIGateway,
			opts:        aiOpts,
			client:      &errHTTPClient{statusCode: 200, body: []byte(`{"result":"ok"}`)},
			shouldRetry: true,
			attempt:     0,
			wantSeed:    tracing.FinalizedStepDynamicSeed(stepID),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tp := newRecordingTracerProvider()
			e := &executor{
				smv2:           &stubRunServiceMD{},
				queue:          &dedupeQueue{},
				log:            logger.VoidLogger(),
				tracerProvider: tp,
			}

			rc := &opErrRunContext{gatewayRunContext{
				mockRunContext: mockRunContext{
					md: sv2.Metadata{
						ID:     sv2.ID{RunID: ulid.MustNew(ulid.Now(), nil), FunctionID: uuid.New()},
						Config: *sv2.InitConfig(&sv2.Config{}),
					},
					httpClient: tt.client,
					attempt:    tt.attempt,
				},
				shouldRetry: tt.shouldRetry,
			}}

			gen := statev1.GeneratorOpcode{Op: tt.op, ID: stepID, Opts: tt.opts}
			edge := queue.PayloadEdge{Edge: inngest.Edge{Incoming: "trigger"}}

			// The handler's own error is covered by
			// TestGatewaySyncLifecycleStatusAndAttempt.
			if tt.op == enums.OpcodeAIGateway {
				_ = e.handleGeneratorAIGateway(context.Background(), rc, gen, edge, OpcodeGroup{})
			} else {
				_ = e.handleGeneratorGateway(context.Background(), rc, gen, edge, OpcodeGroup{})
			}

			var seeds [][]byte
			for _, call := range tp.createCalls {
				if call.name == meta.SpanNameStep {
					seeds = append(seeds, call.opts.Seed)
				}
			}
			require.Equal(t, [][]byte{tt.wantSeed}, seeds)
		})
	}
}

// TestIsRetriedStepError asserts that step metadata is parented to the same
// span emitStepSpan writes: the per-attempt span for an error that will be
// retried, else the step's finalized span.
func TestIsRetriedStepError(t *testing.T) {
	userErr := &statev1.UserError{Name: "Error", Message: "boom"}

	tests := []struct {
		name        string
		op          statev1.GeneratorOpcode
		shouldRetry bool
		want        bool
	}{
		{name: "step error, retryable", op: statev1.GeneratorOpcode{Op: enums.OpcodeStepError, Error: userErr}, shouldRetry: true, want: true},
		{name: "step error, last attempt", op: statev1.GeneratorOpcode{Op: enums.OpcodeStepError, Error: userErr}, shouldRetry: false, want: false},
		{name: "step error, no retry", op: statev1.GeneratorOpcode{Op: enums.OpcodeStepError, Error: &statev1.UserError{Name: "Error", NoRetry: true}}, shouldRetry: true, want: false},
		{name: "gateway error, retryable", op: statev1.GeneratorOpcode{Op: enums.OpcodeGateway, Error: userErr}, shouldRetry: true, want: true},
		{name: "gateway error, last attempt", op: statev1.GeneratorOpcode{Op: enums.OpcodeGateway, Error: userErr}, shouldRetry: false, want: false},
		{name: "gateway success", op: statev1.GeneratorOpcode{Op: enums.OpcodeGateway}, shouldRetry: true, want: false},
		{name: "ai gateway error, retryable", op: statev1.GeneratorOpcode{Op: enums.OpcodeAIGateway, Error: userErr}, shouldRetry: true, want: true},
		{name: "ai gateway error, last attempt", op: statev1.GeneratorOpcode{Op: enums.OpcodeAIGateway, Error: userErr}, shouldRetry: false, want: false},
		{name: "ai gateway success", op: statev1.GeneratorOpcode{Op: enums.OpcodeAIGateway}, shouldRetry: true, want: false},
		{name: "step failed", op: statev1.GeneratorOpcode{Op: enums.OpcodeStepFailed, Error: userErr}, shouldRetry: true, want: false},
		{name: "step run", op: statev1.GeneratorOpcode{Op: enums.OpcodeStepRun}, shouldRetry: true, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rc := &gatewayRunContext{shouldRetry: tt.shouldRetry}
			require.Equal(t, tt.want, isRetriedStepError(&tt.op, rc))
		})
	}
}
