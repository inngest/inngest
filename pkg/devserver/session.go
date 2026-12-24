package devserver

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/api/tel"
	"github.com/inngest/inngest/pkg/api/v2/apiv2endpoint"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/cqrs"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/execution"
	"github.com/inngest/inngest/pkg/execution/queue"
	statev1 "github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/inngest/inngest/pkg/logger"
	apiv2 "github.com/inngest/inngest/proto/gen/api/v2"
	"github.com/inngest/inngestgo"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/oklog/ulid/v2"
)

const (
	sessionEventName = "cli/dev.session"

	sessionInterval = 30 * time.Minute

	// sessionSendTimeout bounds each send while the server runs.
	sessionSendTimeout = 30 * time.Second

	// sessionFinishTimeout is the longest time that Finish delays the exit of
	// the process.
	sessionFinishTimeout = time.Second

	sessionReasonTick     = "tick"
	sessionReasonShutdown = "shutdown"
)

// the function types in the cli/dev.session event.  objects use Object.Kind.
const (
	sessionTypeFunction    = "function"
	sessionTypeObject      = "object"
	sessionTypeAgent       = "agent"
	sessionTypeAgentThread = "agent_thread"
	// sessionUnknown counts runs of functions that are no longer registered.
	sessionUnknown = "unknown"
)

// agentThreadEvent triggers the object that the JS SDK registers beside each
// agent.
const agentThreadEvent = "agent/thread.append"

// Session records what one run of `inngest dev` was used for, and sends it as
// the cli/dev.session telemetry event.  each event has totals since the start,
// so the event with the highest sequence describes the whole session.
//
// events have counts and route patterns only.  app names, function names, URLs,
// and keys must not be added, because they are user data.
//
// every method accepts a nil Session and does nothing.
type Session struct {
	id        ulid.ULID
	startedAt time.Time
	interval  time.Duration
	send      func(context.Context, inngestgo.Event)
	v2Routes  map[string][]sessionRoute

	finish sync.Once

	mu sync.Mutex
	// data is nil until the server starts.
	data     cqrs.Manager
	finished bool
	sequence int

	// scheduled counts runs by function ID.
	scheduled  map[uuid.UUID]int
	completed  int
	failed     int
	cancelled  int
	endpoints  map[string]int
	mcpTools   map[string]int
	mcpClients map[string]struct{}
}

// NewSession returns nil when telemetry is disabled.
func NewSession() *Session {
	if !tel.Enabled() {
		return nil
	}
	return newSession(sessionInterval, tel.SendAndWait)
}

func newSession(interval time.Duration, send func(context.Context, inngestgo.Event)) *Session {
	return &Session{
		id:         ulid.Make(),
		startedAt:  time.Now(),
		interval:   interval,
		send:       send,
		v2Routes:   sessionV2Routes(),
		scheduled:  map[uuid.UUID]int{},
		endpoints:  map[string]int{},
		mcpTools:   map[string]int{},
		mcpClients: map[string]struct{}{},
	}
}

type sessionRoute struct {
	pattern string
	match   *regexp.Regexp
}

// chi sees one handler for the v2 API.  each HTTP binding in service.proto
// has its own path, including alternate paths for the same RPC.
func sessionV2Routes() map[string][]sessionRoute {
	routes := map[string][]sessionRoute{}
	methods := apiv2.File_api_v2_service_proto.Services().ByName("V2").Methods()
	for i := range methods.Len() {
		rpc := methods.Get(i)
		name := string(rpc.Name())
		if strings.HasPrefix(name, "_") || apiv2endpoint.Hidden(name) {
			continue
		}
		for _, binding := range apiv2endpoint.HTTPBindings(rpc) {
			method, path := apiv2endpoint.MethodAndPath(binding)
			if path == "" {
				continue
			}
			routes[method] = append(routes[method], sessionRoute{
				pattern: path,
				match:   sessionPathMatcher(path),
			})
		}
	}
	return routes
}

// a parameter with ** can contain slashes.  the rest of the path must
// still match so that only requests ending in /runs count as session runs.
func sessionPathMatcher(path string) *regexp.Regexp {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		switch {
		case strings.HasSuffix(part, "=**}"):
			parts[i] = ".*"
		case strings.HasPrefix(part, "{"):
			parts[i] = "[^/]+"
		default:
			parts[i] = regexp.QuoteMeta(part)
		}
	}
	return regexp.MustCompile("^" + strings.Join(parts, "/") + "$")
}

// start sends an event on every interval until ctx is done.  Finish sends
// nothing unless start was called.
func (s *Session) start(ctx context.Context, data cqrs.Manager) {
	if s == nil {
		return
	}

	s.mu.Lock()
	s.data = data
	s.mu.Unlock()

	go func() {
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				sendCtx, cancel := context.WithTimeout(ctx, sessionSendTimeout)
				s.report(sendCtx, sessionReasonTick)
				cancel()
			case <-ctx.Done():
				return
			}
		}
	}()
}

// Finish sends the last event of the session and waits for at most
// sessionFinishTimeout.  the signal handler and New both call it.  the second
// caller waits for the first, so neither exits the process during the send.
func (s *Session) Finish() {
	if s == nil {
		return
	}

	s.finish.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), sessionFinishTimeout)
		defer cancel()

		// a database read can ignore ctx, so the wait is outside report.
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.report(ctx, sessionReasonShutdown)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
	})
}

func (s *Session) report(ctx context.Context, reason string) {
	s.mu.Lock()
	data := s.data
	s.mu.Unlock()
	if data == nil {
		return
	}

	registered, err := loadRegistered(ctx, data)
	if err != nil {
		// an event without the registered functions would show a session that
		// has none.
		logger.StdlibLogger(ctx).Debug("could not read session telemetry", "error", err)
		return
	}

	snapshot, ok := s.snapshot(reason, registered)
	if !ok {
		return
	}

	m := tel.NewMetadata(ctx)
	m.Cmd = "inngest dev"
	evt := m.Event(sessionEventName)
	evt.ID = new(fmt.Sprintf("%s-%d", snapshot.SessionID, snapshot.Sequence))
	evt.Data["context"] = snapshot
	s.send(ctx, evt)
}

// sessionSnapshot is the context field of the cli/dev.session event.
type sessionSnapshot struct {
	SessionID  string `json:"session_id"`
	Sequence   int    `json:"sequence"`
	Reason     string `json:"reason"`
	StartedAt  int64  `json:"started_at"`
	DurationMS int64  `json:"duration_ms"`

	UsedAgent  bool `json:"used_agent"`
	UsedObject bool `json:"used_object"`
	UsedMCP    bool `json:"used_mcp"`

	Apps        sessionApps      `json:"apps"`
	Functions   sessionFunctions `json:"functions"`
	FlowControl []string         `json:"flow_control"`
	Runs        sessionRuns      `json:"runs"`
	MCP         sessionMCP       `json:"mcp"`
	Endpoints   map[string]int   `json:"endpoints"`
}

type sessionApps struct {
	Total       int            `json:"total"`
	ByMethod    map[string]int `json:"by_method"`
	BySDK       map[string]int `json:"by_sdk"`
	ByFramework map[string]int `json:"by_framework"`
}

type sessionFunctions struct {
	Total int `json:"total"`
	// Ran is the number of functions with at least one run in this session.
	Ran      int            `json:"ran"`
	ByType   map[string]int `json:"by_type"`
	ByMethod map[string]int `json:"by_method"`
}

type sessionRuns struct {
	Scheduled int            `json:"scheduled"`
	Completed int            `json:"completed"`
	Failed    int            `json:"failed"`
	Cancelled int            `json:"cancelled"`
	ByType    map[string]int `json:"by_type"`
	ByMethod  map[string]int `json:"by_method"`
}

type sessionMCP struct {
	Clients []string       `json:"clients"`
	Tools   map[string]int `json:"tools"`
}

// snapshot returns false for a tick that ends after Finish starts.  otherwise
// the tick would have a higher sequence than the last event.
func (s *Session) snapshot(reason string, registered registeredFunctions) (sessionSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.finished {
		return sessionSnapshot{}, false
	}
	s.finished = reason == sessionReasonShutdown
	s.sequence++

	out := sessionSnapshot{
		SessionID:  s.id.String(),
		Sequence:   s.sequence,
		Reason:     reason,
		StartedAt:  s.startedAt.UnixMilli(),
		DurationMS: time.Since(s.startedAt).Milliseconds(),
		UsedMCP:    len(s.mcpTools) > 0,
		Apps:       registered.apps,
		Functions: sessionFunctions{
			Total:    len(registered.functions),
			Ran:      len(s.scheduled),
			ByType:   map[string]int{},
			ByMethod: map[string]int{},
		},
		FlowControl: registered.flowControl,
		Runs: sessionRuns{
			Completed: s.completed,
			Failed:    s.failed,
			Cancelled: s.cancelled,
			ByType:    map[string]int{},
			ByMethod:  map[string]int{},
		},
		MCP: sessionMCP{
			Clients: slices.Sorted(maps.Keys(s.mcpClients)),
			Tools:   maps.Clone(s.mcpTools),
		},
		Endpoints: maps.Clone(s.endpoints),
	}
	if out.MCP.Clients == nil {
		out.MCP.Clients = []string{}
	}

	for _, fn := range registered.functions {
		out.Functions.ByType[fn.typ]++
		out.Functions.ByMethod[fn.method]++
	}
	out.UsedAgent = out.Functions.ByType[sessionTypeAgent]+out.Functions.ByType[sessionTypeAgentThread] > 0
	out.UsedObject = out.Functions.ByType[sessionTypeObject] > 0

	for id, count := range s.scheduled {
		fn, ok := registered.functions[id]
		if !ok {
			fn = registeredFunction{
				typ:    sessionUnknown,
				method: sessionUnknown,
			}
		}
		out.Runs.Scheduled += count
		out.Runs.ByType[fn.typ] += count
		out.Runs.ByMethod[fn.method] += count
	}
	return out, true
}

type registeredFunction struct {
	typ    string
	method string
}

type registeredFunctions struct {
	apps        sessionApps
	functions   map[uuid.UUID]registeredFunction
	flowControl []string
}

// loadRegistered reads the database because serve and connect apps register
// through devapi, and API apps register through the checkpoint API.
func loadRegistered(ctx context.Context, data cqrs.Manager) (registeredFunctions, error) {
	apps, err := data.GetApps(ctx, consts.DevServerEnvID, nil)
	if err != nil {
		return registeredFunctions{}, fmt.Errorf("could not load apps: %w", err)
	}
	fns, err := data.GetFunctions(ctx)
	if err != nil {
		return registeredFunctions{}, fmt.Errorf("could not load functions: %w", err)
	}

	out := registeredFunctions{
		apps: sessionApps{
			ByMethod:    map[string]int{},
			BySDK:       map[string]int{},
			ByFramework: map[string]int{},
		},
		functions: map[uuid.UUID]registeredFunction{},
	}

	methods := map[uuid.UUID]string{}
	for _, app := range apps {
		// an app without a name is a URL that never synced.
		if app.Name == "" {
			continue
		}
		method := app.Method
		if method == "" {
			method = enums.AppMethodServe.String()
		}
		methods[app.ID] = method
		out.apps.Total++
		out.apps.ByMethod[method]++
		if app.SdkLanguage != "" {
			out.apps.BySDK[app.SdkLanguage]++
		}
		if app.Framework.String != "" {
			out.apps.ByFramework[app.Framework.String]++
		}
	}

	flowControl := map[string]struct{}{}
	for _, row := range fns {
		fn, err := row.InngestFunction()
		if err != nil {
			return registeredFunctions{}, fmt.Errorf("could not parse function config: %w", err)
		}
		method, ok := methods[row.AppID]
		if !ok {
			method = sessionUnknown
		}
		out.functions[row.ID] = registeredFunction{
			typ:    functionType(fn),
			method: method,
		}
		for _, feature := range flowControlFeatures(fn) {
			flowControl[feature] = struct{}{}
		}
	}
	out.flowControl = slices.Sorted(maps.Keys(flowControl))
	if out.flowControl == nil {
		out.flowControl = []string{}
	}
	return out, nil
}

// functionType separates agents from the functions and objects that users
// write.  the JS SDK registers an agent as a function with the metadata type
// "agent", and a thread object beside it.
//
// agent metadata also has the system prompt.  only the type is read here.
func functionType(fn *inngest.Function) string {
	metadataType, _ := fn.Metadata["type"].(string)
	if fn.Object == nil {
		if metadataType == "agent" {
			return sessionTypeAgent
		}
		return sessionTypeFunction
	}

	// SDKs before function metadata send only the trigger.
	for _, trigger := range fn.Triggers {
		if trigger.EventTrigger != nil && trigger.Event == agentThreadEvent {
			return sessionTypeAgentThread
		}
	}
	if _, ok := fn.Metadata["agent"].(string); ok && metadataType == "thread" {
		return sessionTypeAgentThread
	}
	return fn.Object.Kind
}

// flowControlFeatures returns the flow control that the user configured.
// registration adds a limit of 1 to every object and an app limit to every
// connect function, and those are left out.
func flowControlFeatures(fn *inngest.Function) []string {
	var out []string
	add := func(name string, used bool) {
		if used {
			out = append(out, name)
		}
	}

	if fn.Concurrency != nil {
		add("step_concurrency", slices.ContainsFunc(fn.Concurrency.Limits, func(c inngest.StepConcurrency) bool {
			return c.Limit > 0
		}))
		add("fn_concurrency", fn.Object == nil && slices.ContainsFunc(fn.Concurrency.Fn, func(c inngest.FnConcurrency) bool {
			return c.EffectiveScope() == inngest.FnConcurrencyScopeFn
		}))
	}
	if fn.RateLimit != nil {
		// registration stores the SDK's idempotency option as this rate limit.
		idempotency := fn.RateLimit.Limit == 1 && fn.RateLimit.Period == consts.FunctionIdempotencyPeriod.String()
		add("idempotency", idempotency)
		add("rate_limit", !idempotency)
	}
	add("throttle", fn.Throttle != nil)
	add("debounce", fn.Debounce != nil)
	add("batch", fn.EventBatch != nil && fn.EventBatch.IsEnabled())
	add("priority", fn.Priority != nil && fn.Priority.Run != nil)
	add("singleton", fn.Singleton != nil)
	return out
}

// middleware counts requests by method and route pattern.  the raw path is
// never recorded, because /e/{key} has the event key in it.
func (s *Session) middleware(next http.Handler) http.Handler {
	if s == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		// w is passed on unchanged, because streaming handlers need its
		// Flusher and Hijacker.
		next.ServeHTTP(w, r)

		// chi knows the pattern only after the request is routed.
		pattern := s.routePattern(r.Method, path, chi.RouteContext(r.Context()).RoutePattern())
		if pattern == "" {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.endpoints[r.Method+" "+pattern]++
	})
}

// routePattern returns an empty string for requests that are not API requests.
func (s *Session) routePattern(method, path, pattern string) string {
	switch {
	case pattern == "", pattern == "/*", pattern == "/assets/*", pattern == "/images/*", strings.HasPrefix(pattern, "/{file}"):
		// unknown paths, UI pages, and static files.
		return ""
	}

	// the v2 API is served at /v2 and /api/v2.
	if v2Path, ok := strings.CutPrefix(strings.TrimPrefix(path, "/api"), "/v2"); ok && strings.HasPrefix(v2Path, "/") {
		for _, route := range s.v2Routes[method] {
			if route.match.MatchString(v2Path) {
				return "/v2" + route.pattern
			}
		}
		return strings.TrimPrefix(pattern, "/api")
	}
	return pattern
}

// mcpMiddleware counts tool calls and records the clients that make them.  the
// arguments are never recorded.
func (s *Session) mcpMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	if s == nil {
		return next
	}
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		params, ok := req.GetParams().(*mcp.CallToolParamsRaw)
		// a call to an unknown tool returns an error, and its name can be any
		// string.
		if err != nil || !ok {
			return result, err
		}

		client := ""
		if session, ok := req.GetSession().(*mcp.ServerSession); ok {
			if init := session.InitializeParams(); init != nil && init.ClientInfo != nil {
				client = init.ClientInfo.Name
			}
		}

		s.mu.Lock()
		defer s.mu.Unlock()
		s.mcpTools[params.Name]++
		if client != "" {
			s.mcpClients[client] = struct{}{}
		}
		return result, nil
	}
}

// sessionListener counts runs in the session.
type sessionListener struct {
	execution.NoopLifecyceListener

	session *Session
}

func (l sessionListener) OnFunctionScheduled(
	_ context.Context,
	md statev2.Metadata,
	_ queue.Item,
	_ []event.TrackedEvent,
) {
	l.session.record(func(s *Session) {
		s.scheduled[md.ID.FunctionID]++
	})
}

func (l sessionListener) OnFunctionFinished(
	_ context.Context,
	_ statev2.Metadata,
	_ queue.Item,
	_ []json.RawMessage,
	resp statev1.DriverResponse,
) {
	l.session.record(func(s *Session) {
		if resp.Err != nil {
			s.failed++
			return
		}
		s.completed++
	})
}

func (l sessionListener) OnFunctionCancelled(
	_ context.Context,
	_ statev2.Metadata,
	_ execution.CancelRequest,
	_ []json.RawMessage,
) {
	l.session.record(func(s *Session) {
		s.cancelled++
	})
}

func (s *Session) record(update func(*Session)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	update(s)
}
