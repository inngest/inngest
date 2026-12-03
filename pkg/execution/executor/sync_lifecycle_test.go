package executor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/exechttp"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	telemetrytrace "github.com/inngest/inngest/pkg/telemetry/trace"
	"github.com/inngest/inngest/pkg/tracing"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

type recordingSyncLifecycle struct {
	execution.NoopSyncLifecycleListener
	finishedCalls   int
	scheduledCalls  int
	scheduledEvents []json.RawMessage
}

func (r *recordingSyncLifecycle) OnFunctionFinished(context.Context, sv2.Metadata, queue.Item, []json.RawMessage, statev1.DriverResponse, time.Time) {
	r.finishedCalls++
}

func (r *recordingSyncLifecycle) OnFunctionScheduled(_ context.Context, _ sv2.Metadata, _ queue.Item, events []json.RawMessage) {
	r.scheduledCalls++
	r.scheduledEvents = events
}

func TestRunFunctionScheduledSyncListenersMaterializesOnlyForListeners(t *testing.T) {
	ctx := context.Background()
	serialized, err := event.NewSerializedEvents([]json.RawMessage{
		json.RawMessage(`{"name":"first"}`),
		json.RawMessage(`{"name":"second"}`),
	})
	require.NoError(t, err)
	e := &executor{log: logger.VoidLogger()}

	allocs := testing.AllocsPerRun(100, func() {
		newState := sv2.CreateState{SerializedEvents: serialized}
		e.prepareStateEventsForSyncListeners(&newState)
	})
	require.Zero(t, allocs, "serialized payloads must not be materialized without listeners")

	sync := &recordingSyncLifecycle{}
	e.syncLifecycles = []execution.SyncLifecycleListener{sync}
	newState := sv2.CreateState{SerializedEvents: serialized}
	listenerEvents := e.prepareStateEventsForSyncListeners(&newState)
	require.Empty(t, newState.SerializedEvents)
	require.Equal(t, listenerEvents, newState.Events)
	e.notifyFunctionScheduledSyncListeners(ctx, sv2.Metadata{}, queue.Item{}, listenerEvents)
	require.Equal(t, 1, sync.scheduledCalls)
	require.Equal(t, []json.RawMessage{
		json.RawMessage(`{"name":"first"}`),
		json.RawMessage(`{"name":"second"}`),
	}, sync.scheduledEvents)
	require.Same(t, &newState.Events[0][0], &sync.scheduledEvents[0][0], "state creation and listeners must share one materialization")
}

type recordingScheduleRunService struct {
	sv2.RunService
	createCalled   bool
	createEvents   []json.RawMessage
	persistedEvent []json.RawMessage
}

func (r *recordingScheduleRunService) Create(_ context.Context, s sv2.CreateState) (sv2.State, error) {
	r.createCalled = true
	r.createEvents = s.Events
	r.persistedEvent = make([]json.RawMessage, len(s.Events))
	for i, evt := range s.Events {
		r.persistedEvent[i] = append(json.RawMessage(nil), evt...)
	}
	return sv2.State{Metadata: s.Metadata, Events: s.Events}, nil
}

type mutatingScheduledSyncLifecycle struct {
	execution.NoopSyncLifecycleListener
	runService        *recordingScheduleRunService
	called            bool
	createCalledFirst bool
	receivedEvents    []json.RawMessage
}

func (l *mutatingScheduledSyncLifecycle) OnFunctionScheduled(_ context.Context, _ sv2.Metadata, _ queue.Item, events []json.RawMessage) {
	l.called = true
	l.createCalledFirst = l.runService.createCalled
	l.receivedEvents = make([]json.RawMessage, len(events))
	for i, evt := range events {
		l.receivedEvents[i] = append(json.RawMessage(nil), evt...)
	}
	events[0][0] = 'x'
}

func TestScheduleCreatesStateBeforeInvokingSyncListenerWithSharedEvents(t *testing.T) {
	rawEvents := []json.RawMessage{
		json.RawMessage(`{"name":"first"}`),
		json.RawMessage(`{"name":"second"}`),
	}
	serialized, err := event.NewSerializedEvents(rawEvents)
	require.NoError(t, err)
	runService := &recordingScheduleRunService{}
	listener := &mutatingScheduledSyncLifecycle{runService: runService}
	e := &executor{
		log:               logger.VoidLogger(),
		smv2:              runService,
		syncLifecycles:    []execution.SyncLifecycleListener{listener},
		tracerProvider:    tracing.NewNoopTracerProvider(),
		conditionalTracer: telemetrytrace.NoopConditionalTracer(),
	}
	firstEventID := ulid.Make()
	secondEventID := ulid.Make()
	req := execution.ScheduleRequest{
		AccountID:   uuid.New(),
		WorkspaceID: uuid.New(),
		AppID:       uuid.New(),
		Function: inngest.Function{
			ID:              uuid.New(),
			FunctionVersion: 1,
			Name:            "sync-listener-ordering",
		},
		Events: []event.TrackedEvent{
			event.InternalEvent{
				ID: firstEventID,
				Event: event.Event{
					ID:        firstEventID.String(),
					Name:      "test/sync-listener-ordering.first",
					Timestamp: time.Now().UnixMilli(),
					Data:      map[string]any{},
				},
			},
			event.InternalEvent{
				ID: secondEventID,
				Event: event.Event{
					ID:        secondEventID.String(),
					Name:      "test/sync-listener-ordering.second",
					Timestamp: time.Now().UnixMilli(),
					Data:      map[string]any{},
				},
			},
		},
		SerializedEvents: serialized,
		RunMode:          enums.RunModeSync,
	}

	_, _, err = e.schedule(context.Background(), req, ulid.Make(), "test-key", false, nil)
	require.NoError(t, err)
	require.True(t, listener.called)
	require.True(t, listener.createCalledFirst, "state creation must complete before invoking the listener")
	require.Equal(t, rawEvents, listener.receivedEvents)
	require.Equal(t, rawEvents, runService.persistedEvent, "listener mutation must not alter persisted state")
	require.Equal(t, byte('x'), runService.createEvents[0][0], "state creation and listener must receive the same backing bytes")
}

func TestRunFunctionFinishedLifecycleCallsSyncListenerInline(t *testing.T) {
	sync := &recordingSyncLifecycle{}
	e := &executor{
		syncLifecycles: []execution.SyncLifecycleListener{sync},
	}

	e.RunFunctionFinishedLifecycle(context.Background(), sv2.Metadata{}, queue.Item{}, nil, statev1.DriverResponse{})

	// No channel/timeout wait needed: if this passes without any
	// synchronization, the call happened inline before
	// RunFunctionFinishedLifecycle returned — proving synchronous dispatch.
	require.Equal(t, 1, sync.finishedCalls)
}

type asyncOnlyLifecycle struct {
	execution.NoopLifecyceListener
	done chan struct{}
}

func (a *asyncOnlyLifecycle) OnFunctionFinished(context.Context, sv2.Metadata, queue.Item, []json.RawMessage, statev1.DriverResponse) {
	close(a.done)
}

func TestRunFunctionFinishedLifecycleSyncListenerDoesNotAffectAsyncListeners(t *testing.T) {
	async := &asyncOnlyLifecycle{done: make(chan struct{})}
	sync := &recordingSyncLifecycle{}
	e := &executor{
		lifecycles:     []execution.LifecycleListener{async},
		syncLifecycles: []execution.SyncLifecycleListener{sync},
	}

	e.RunFunctionFinishedLifecycle(context.Background(), sv2.Metadata{}, queue.Item{}, nil, statev1.DriverResponse{})

	// The sync listener already ran inline by the time we get here.
	require.Equal(t, 1, sync.finishedCalls)

	// The async listener runs on its own goroutine — it must eventually run,
	// but is not required to have run yet.
	select {
	case <-async.done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async listener")
	}
}

// TestSyncLifecycleRegistrationIsStaticOptionOnly locks the registration
// contract documented on execution.SyncLifecycleListener: sync listeners are
// supplied once at construction, via WithSyncLifecycleListeners, and there is
// deliberately no post-construction mutator. A dynamic AddSyncLifecycleListener
// (the counterpart AddLifecycleListener provides for async listeners) would let
// a consumer register with some dispatchers but not others, leaving a listener
// observing only part of a run's lifecycle -- so its absence is part of the
// contract, not an oversight.
func TestSyncLifecycleRegistrationIsStaticOptionOnly(t *testing.T) {
	// The option is a real registration path: a listener supplied through it
	// lands in the same slice the dispatchers fan out over.
	sync := &recordingSyncLifecycle{}
	e := &executor{log: logger.VoidLogger()}
	require.NoError(t, WithSyncLifecycleListeners(sync)(e))

	e.RunFunctionFinishedLifecycle(context.Background(), sv2.Metadata{}, queue.Item{}, nil, statev1.DriverResponse{})
	require.Equal(t, 1, sync.finishedCalls)

	// ...and it is the *only* registration path. Neither the concrete
	// *executor nor the execution.Executor interface may expose a mutator for
	// sync listeners.
	for _, typ := range []reflect.Type{
		reflect.TypeOf(&executor{}),
		reflect.TypeOf((*execution.Executor)(nil)).Elem(),
	} {
		for i := 0; i < typ.NumMethod(); i++ {
			name := typ.Method(i).Name
			if !strings.Contains(name, "Sync") {
				continue
			}
			require.False(t,
				strings.HasPrefix(name, "Add") || strings.HasPrefix(name, "Set") || strings.HasPrefix(name, "Register"),
				"%s.%s: sync lifecycle listeners are registered statically via WithSyncLifecycleListeners; adding a runtime mutator breaks that contract",
				typ, name,
			)
		}
	}
}

type gatewaySyncCall struct {
	userErr *statev1.UserError
	status  enums.StepStatus
	attempt int
}

type recordingGatewaySyncLifecycle struct {
	execution.NoopSyncLifecycleListener
	calls []gatewaySyncCall
}

func (r *recordingGatewaySyncLifecycle) OnStepGatewayRequestFinished(
	_ context.Context,
	_ sv2.Metadata,
	_ queue.Item,
	_ inngest.Edge,
	_ statev1.GeneratorOpcode,
	_ *http.Response,
	userErr *statev1.UserError,
	status enums.StepStatus,
	attempt int,
	_ time.Time,
) {
	r.calls = append(r.calls, gatewaySyncCall{userErr: userErr, status: status, attempt: attempt})
}

type gatewayRunContext struct {
	mockRunContext
	shouldRetry bool
}

func (g *gatewayRunContext) ShouldRetry() bool { return g.shouldRetry }

type errHTTPClient struct {
	statusCode int
	body       []byte
	err        error
}

func (c *errHTTPClient) DoRequest(_ context.Context, _ exechttp.SerializableRequest) (*exechttp.Response, error) {
	if c.err != nil {
		return nil, c.err
	}
	return &exechttp.Response{StatusCode: c.statusCode, Body: c.body}, nil
}

func TestGatewaySyncLifecycleStatusAndAttempt(t *testing.T) {
	tests := []struct {
		name        string
		op          enums.Opcode
		opts        json.RawMessage
		client      exechttp.RequestExecutor
		shouldRetry bool
		attempt     int
		wantErr     bool
		wantUserErr bool
		wantStatus  enums.StepStatus
	}{
		{
			name:        "gateway retryable error",
			op:          enums.OpcodeGateway,
			opts:        json.RawMessage(`{"url":"https://example.com","method":"GET"}`),
			client:      &errHTTPClient{err: errors.New("dial timeout")},
			shouldRetry: true,
			attempt:     1,
			wantErr:     true,
			wantUserErr: true,
			wantStatus:  enums.StepStatusErrored,
		},
		{
			name:        "gateway terminal failure",
			op:          enums.OpcodeGateway,
			opts:        json.RawMessage(`{"url":"https://example.com","method":"GET"}`),
			client:      &errHTTPClient{err: errors.New("dial timeout")},
			shouldRetry: false,
			attempt:     3,
			wantErr:     false,
			wantUserErr: true,
			wantStatus:  enums.StepStatusFailed,
		},
		{
			name:        "gateway success",
			op:          enums.OpcodeGateway,
			opts:        json.RawMessage(`{"url":"https://example.com","method":"GET"}`),
			client:      &errHTTPClient{statusCode: 200, body: []byte(`ok`)},
			shouldRetry: true,
			attempt:     0,
			wantErr:     false,
			wantUserErr: false,
			wantStatus:  enums.StepStatusCompleted,
		},
		{
			name:        "ai gateway retryable error",
			op:          enums.OpcodeAIGateway,
			opts:        json.RawMessage(`{"url":"","format":"openai-chat","body":{}}`),
			client:      &errHTTPClient{statusCode: 500, body: []byte(`fail`)},
			shouldRetry: true,
			attempt:     2,
			wantErr:     true,
			wantUserErr: true,
			wantStatus:  enums.StepStatusErrored,
		},
		{
			name:        "ai gateway terminal failure",
			op:          enums.OpcodeAIGateway,
			opts:        json.RawMessage(`{"url":"","format":"openai-chat","body":{}}`),
			client:      &errHTTPClient{statusCode: 500, body: []byte(`fail`)},
			shouldRetry: false,
			attempt:     3,
			wantErr:     false,
			wantUserErr: true,
			wantStatus:  enums.StepStatusFailed,
		},
		{
			name:        "ai gateway success",
			op:          enums.OpcodeAIGateway,
			opts:        json.RawMessage(`{"url":"","format":"openai-chat","body":{}}`),
			client:      &errHTTPClient{statusCode: 200, body: []byte(`{"result":"ok"}`)},
			shouldRetry: true,
			attempt:     0,
			wantErr:     false,
			wantUserErr: false,
			wantStatus:  enums.StepStatusCompleted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recordingGatewaySyncLifecycle{}
			e := &executor{
				smv2:           &stubRunServiceMD{},
				queue:          &dedupeQueue{},
				log:            logger.VoidLogger(),
				tracerProvider: tracing.NewNoopTracerProvider(),
				syncLifecycles: []execution.SyncLifecycleListener{rec},
			}

			rc := &gatewayRunContext{
				mockRunContext: mockRunContext{
					md: sv2.Metadata{
						ID:     sv2.ID{RunID: ulid.MustNew(ulid.Now(), nil), FunctionID: uuid.New()},
						Config: *sv2.InitConfig(&sv2.Config{}),
					},
					httpClient: tt.client,
					attempt:    tt.attempt,
				},
				shouldRetry: tt.shouldRetry,
			}

			gen := statev1.GeneratorOpcode{
				Op:   tt.op,
				ID:   "gw-1",
				Opts: tt.opts,
			}
			edge := queue.PayloadEdge{Edge: inngest.Edge{Incoming: "trigger"}}

			var err error
			if tt.op == enums.OpcodeAIGateway {
				err = e.handleGeneratorAIGateway(context.Background(), rc, gen, edge, OpcodeGroup{})
			} else {
				err = e.handleGeneratorGateway(context.Background(), rc, gen, edge, OpcodeGroup{})
			}

			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Len(t, rec.calls, 1)
			require.Equal(t, tt.wantStatus, rec.calls[0].status)
			require.Equal(t, tt.attempt, rec.calls[0].attempt)
			if tt.wantUserErr {
				require.NotNil(t, rec.calls[0].userErr)
			} else {
				require.Nil(t, rec.calls[0].userErr)
			}
		})
	}
}
