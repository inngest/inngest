package devserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/sdk"
	"github.com/inngest/inngestgo"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// eventSink stores the events that a session sends.
type eventSink struct {
	mu     sync.Mutex
	events []inngestgo.Event
}

func (e *eventSink) send(_ context.Context, evt inngestgo.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, evt)
}

func (e *eventSink) snapshots() []sessionSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]sessionSnapshot, 0, len(e.events))
	for _, evt := range e.events {
		out = append(out, evt.Data["context"].(sessionSnapshot))
	}
	return out
}

func sdkFunction(slug string, change func(*sdk.SDKFunction)) sdk.SDKFunction {
	fn := sdk.SDKFunction{
		Name: slug,
		Slug: slug,
		Steps: map[string]sdk.SDKStep{
			"step": {
				ID:   "step",
				Name: "step",
				Runtime: map[string]any{
					"url": "http://localhost:3000/secret-url",
				},
			},
		},
	}
	fn.Triggers = []inngest.Trigger{
		{
			EventTrigger: &inngest.EventTrigger{
				Event: "secret/event",
			},
		},
	}
	if change != nil {
		change(&fn)
	}
	return fn
}

func objectBlock(kind string) *inngest.Object {
	return &inngest.Object{
		Kind:    kind,
		Key:     "event.data.secretKey",
		IdleTTL: consts.DefaultObjectIdleTTL,
	}
}

func registerApp(t *testing.T, ds *devserver, name string, connect bool, fns ...sdk.SDKFunction) {
	t.Helper()
	req := sdk.RegisterRequest{
		V:         "1",
		URL:       "http://localhost:3000/" + name,
		AppName:   name,
		SDK:       "js:v4.28.0",
		Framework: "nextjs",
		Functions: fns,
		Capabilities: sdk.Capabilities{
			Object: sdk.ObjectV1,
		},
	}
	if connect {
		req.DeployType = sdk.DeployTypeConnect
		req.Capabilities.Connect = sdk.ConnectV1
	}
	_, err := (devapi{devserver: ds}).register(t.Context(), req)
	require.NoError(t, err)
}

func TestSessionSnapshot(t *testing.T) {
	ds := newTestDevServer(t)
	key := "event.data.secretKey"
	registerApp(t, ds, "secret-serve", false,
		sdkFunction("secret-throttled", func(fn *sdk.SDKFunction) {
			fn.Throttle = &inngest.Throttle{
				Limit:  1,
				Burst:  1,
				Period: time.Minute,
				Key:    &key,
			}
		}),
		sdkFunction("secret-agent", func(fn *sdk.SDKFunction) {
			fn.Metadata = map[string]any{
				"type":   "agent",
				"system": "secret prompt",
			}
		}),
		sdkFunction("secret-agent-thread", func(fn *sdk.SDKFunction) {
			fn.Object = objectBlock("object")
			fn.Metadata = map[string]any{
				"type":  "thread",
				"agent": "secret-agent",
			}
		}),
	)
	registerApp(t, ds, "secret-connect", true, sdkFunction("secret-plain", nil))

	sink := &eventSink{}
	session := newSession(time.Hour, sink.send)
	session.start(t.Context(), ds.Data)

	fns, err := ds.Data.GetFunctions(t.Context())
	require.NoError(t, err)
	listener := sessionListener{session: session}
	schedule := func(id uuid.UUID) {
		md := statev2.Metadata{
			ID: statev2.ID{
				FunctionID: id,
			},
		}
		listener.OnFunctionScheduled(t.Context(), md, queue.Item{}, nil)
	}
	for _, fn := range fns {
		if strings.Contains(fn.Slug, "secret-plain") {
			schedule(fn.ID)
			schedule(fn.ID)
		}
	}
	schedule(uuid.New())
	message := "failed"
	listener.OnFunctionFinished(t.Context(), statev2.Metadata{}, queue.Item{}, nil, statev1.DriverResponse{})
	listener.OnFunctionFinished(t.Context(), statev2.Metadata{}, queue.Item{}, nil, statev1.DriverResponse{Err: &message})
	listener.OnFunctionCancelled(t.Context(), statev2.Metadata{}, execution.CancelRequest{}, nil)

	session.Finish()
	require.Len(t, sink.events, 1)
	got := sink.snapshots()[0]

	require.Equal(t, sessionReasonShutdown, got.Reason)
	require.Equal(t, got.SessionID+"-1", *sink.events[0].ID)
	require.True(t, got.UsedAgent)
	// the only object is the thread that belongs to the agent.
	require.False(t, got.UsedObject)
	require.False(t, got.UsedMCP)
	require.Equal(t, sessionApps{
		Total:       2,
		ByMethod:    map[string]int{"serve": 1, "connect": 1},
		BySDK:       map[string]int{"js": 2},
		ByFramework: map[string]int{"nextjs": 2},
	}, got.Apps)
	require.Equal(t, sessionFunctions{
		Total:    4,
		Ran:      2,
		ByType:   map[string]int{"function": 2, "agent": 1, "agent_thread": 1},
		ByMethod: map[string]int{"serve": 3, "connect": 1},
	}, got.Functions)
	// the limits that registration adds to objects and connect functions are
	// not in the list.
	require.Equal(t, []string{"throttle"}, got.FlowControl)
	require.Equal(t, sessionRuns{
		Scheduled: 3,
		Completed: 1,
		Failed:    1,
		Cancelled: 1,
		ByType:    map[string]int{"function": 2, "unknown": 1},
		ByMethod:  map[string]int{"connect": 2, "unknown": 1},
	}, got.Runs)

	byt, err := json.Marshal(sink.events[0])
	require.NoError(t, err)
	require.NotContains(t, string(byt), "secret")
}

func TestSessionFunctionType(t *testing.T) {
	threadTriggers := []inngest.Trigger{
		{
			EventTrigger: &inngest.EventTrigger{
				Event: agentThreadEvent,
			},
		},
	}
	for name, tt := range map[string]struct {
		fn   inngest.Function
		want string
	}{
		"function":                {inngest.Function{}, "function"},
		"agent":                   {inngest.Function{Metadata: map[string]any{"type": "agent"}}, "agent"},
		"object":                  {inngest.Function{Object: objectBlock("object")}, "object"},
		"fsm":                     {inngest.Function{Object: objectBlock("fsm")}, "fsm"},
		"thread without metadata": {inngest.Function{Object: objectBlock("object"), Triggers: threadTriggers}, "agent_thread"},
		"user object with a type": {inngest.Function{Object: objectBlock("object"), Metadata: map[string]any{"type": "thread"}}, "object"},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tt.want, functionType(&tt.fn))
		})
	}
}

func TestSessionFlowControl(t *testing.T) {
	expr := "event.data.id"
	fnLimit := &inngest.ConcurrencyLimits{Fn: []inngest.FnConcurrency{{Limit: 1}}}
	for name, tt := range map[string]struct {
		fn   inngest.Function
		want []string
	}{
		"none":             {inngest.Function{}, nil},
		"step concurrency": {inngest.Function{Concurrency: &inngest.ConcurrencyLimits{Limits: []inngest.StepConcurrency{{Limit: 2}}}}, []string{"step_concurrency"}},
		"fn concurrency":   {inngest.Function{Concurrency: fnLimit}, []string{"fn_concurrency"}},
		"object limit":     {inngest.Function{Concurrency: fnLimit, Object: objectBlock("object")}, nil},
		"connect limit": {inngest.Function{Concurrency: &inngest.ConcurrencyLimits{
			Fn: []inngest.FnConcurrency{{Scope: inngest.FnConcurrencyScopeApp}},
		}}, nil},
		"rate limit": {inngest.Function{RateLimit: &inngest.RateLimit{Limit: 5, Period: "1m"}}, []string{"rate_limit"}},
		"idempotency": {inngest.Function{RateLimit: &inngest.RateLimit{
			Limit:  1,
			Period: consts.FunctionIdempotencyPeriod.String(),
		}}, []string{"idempotency"}},
		"throttle":  {inngest.Function{Throttle: &inngest.Throttle{}}, []string{"throttle"}},
		"debounce":  {inngest.Function{Debounce: &inngest.Debounce{}}, []string{"debounce"}},
		"batch":     {inngest.Function{EventBatch: &inngest.EventBatchConfig{MaxSize: 2, Timeout: "1s"}}, []string{"batch"}},
		"priority":  {inngest.Function{Priority: &inngest.Priority{Run: &expr}}, []string{"priority"}},
		"singleton": {inngest.Function{Singleton: &inngest.Singleton{Mode: enums.SingletonModeSkip}}, []string{"singleton"}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tt.want, flowControlFeatures(&tt.fn))
		})
	}
}

func TestSessionEndpoints(t *testing.T) {
	session := newSession(time.Hour, nil)
	server, err := api.NewAPI(api.Options{
		Logger:     logger.StdlibLogger(t.Context()),
		Middleware: []func(http.Handler) http.Handler{session.middleware},
	})
	require.NoError(t, err)

	ok := func(w http.ResponseWriter, _ *http.Request) {
		_, canFlush := w.(http.Flusher)
		require.True(t, canFlush)
		w.WriteHeader(http.StatusOK)
	}
	dev := chi.NewRouter()
	dev.Get("/dev", ok)
	dev.Get("/assets/*", ok)
	dev.Get("/{file}.png", ok)
	dev.NotFound(ok)
	dev.Route("/v1", func(r chi.Router) {
		r.Get("/runs/{runID}", ok)
	})
	v2 := chi.NewRouter()
	v2.Mount("/", http.HandlerFunc(ok))
	server.Mount("/", dev)
	server.Mount("/v2", v2)
	server.Mount("/api/v2", v2)

	for _, request := range []string{
		"GET /health",
		"POST /e/secret-key",
		"GET /dev",
		"GET /v1/runs/secret-run",
		"GET /v2/runs/secret-run",
		"GET /api/v2/runs/secret-run",
		"GET /v2/apps/app/functions/fn/experiments",
		"GET /api/v2/apps/app/functions/fn/experiments",
		"GET /v2/apps/app/functions/fn/experiments/team/checkout",
		"GET /api/v2/apps/app/functions/fn/experiments/team%2Fcheckout",
		"GET /v2/sessions/team/a/b/runs",
		"GET /api/v2/sessions/team/a%2Fb/runs",
		"GET /v2/sessions/team/a/b/other",
		"POST /v2/sessions/team/a/b/runs",
		"GET /v2/secret-unknown",
		"GET /assets/index.js",
		"GET /logo.png",
		"GET /runs/secret-page",
	} {
		method, path, _ := strings.Cut(request, " ")
		server.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, strings.NewReader("{}")))
	}

	require.Equal(t, map[string]int{
		"GET /health":           1,
		"POST /e/{key}":         1,
		"GET /dev":              1,
		"GET /v1/runs/{runID}":  1,
		"GET /v2/runs/{run_id}": 2,
		"GET /v2/apps/{app_id}/functions/{function_id}/experiments":                    2,
		"GET /v2/apps/{app_id}/functions/{function_id}/experiments/{experiment_id=**}": 2,
		"GET /v2/sessions/{session_key}/{session_id=**}/runs":                          2,
		"GET /v2/*":  2,
		"POST /v2/*": 1,
	}, session.endpoints)
}

func TestSessionMCP(t *testing.T) {
	session := newSession(time.Hour, nil)
	h := newMCPHandler(nil, nil, 0, nil)
	h.session = session
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	_, err := h.getMCPServer().Connect(t.Context(), serverTransport, nil)
	require.NoError(t, err)
	client := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1"}, nil)
	conn, err := client.Connect(t.Context(), clientTransport, nil)
	require.NoError(t, err)
	defer conn.Close()

	_, err = conn.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.Empty(t, session.mcpTools)
	require.Empty(t, session.mcpClients)

	_, err = conn.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_docs"})
	require.NoError(t, err)
	_, err = conn.CallTool(t.Context(), &mcp.CallToolParams{Name: "secret-tool"})
	require.Error(t, err)

	require.Equal(t, map[string]int{"list_docs": 1}, session.mcpTools)
	snapshot, ok := session.snapshot(sessionReasonTick, registeredFunctions{})
	require.True(t, ok)
	require.True(t, snapshot.UsedMCP)
	require.Equal(t, []string{"claude-code"}, snapshot.MCP.Clients)
}

func TestSessionLifecycle(t *testing.T) {
	t.Run("nil session does nothing", func(t *testing.T) {
		var session *Session
		session.start(t.Context(), nil)
		sessionListener{}.OnFunctionScheduled(t.Context(), statev2.Metadata{}, queue.Item{}, nil)
		require.NotNil(t, session.middleware(http.NotFoundHandler()))
		session.Finish()
	})

	t.Run("a server that did not start sends nothing", func(t *testing.T) {
		sink := &eventSink{}
		newSession(time.Hour, sink.send).Finish()
		require.Empty(t, sink.snapshots())
	})

	t.Run("ticks, then one last event", func(t *testing.T) {
		sink := &eventSink{}
		session := newSession(5*time.Millisecond, sink.send)
		session.start(t.Context(), newTestDevServer(t).Data)
		require.Eventually(t, func() bool {
			return len(sink.snapshots()) >= 2
		}, 5*time.Second, 5*time.Millisecond)

		var wg sync.WaitGroup
		for range 5 {
			wg.Go(session.Finish)
		}
		wg.Wait()
		session.report(t.Context(), sessionReasonTick)

		highest, shutdowns := sessionSnapshot{}, 0
		for _, snapshot := range sink.snapshots() {
			if snapshot.Sequence > highest.Sequence {
				highest = snapshot
			}
			if snapshot.Reason == sessionReasonShutdown {
				shutdowns++
			}
		}
		require.Equal(t, 1, shutdowns)
		require.Equal(t, sessionReasonShutdown, highest.Reason)
	})

	t.Run("Finish returns when a send does not", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		session := newSession(time.Hour, func(context.Context, inngestgo.Event) {
			<-release
		})
		session.start(t.Context(), newTestDevServer(t).Data)
		start := time.Now()
		session.Finish()
		require.Less(t, time.Since(start), 5*time.Second)
	})
}
