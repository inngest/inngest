package devserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	ossv2 "github.com/inngest/inngest/pkg/api/v2"
	"github.com/inngest/inngest/pkg/api/v2/apiv2base"
	"github.com/inngest/inngest/pkg/api/v2/apiv2endpoint"
	"github.com/inngest/inngest/pkg/api/v2/apiv2operations"
	"github.com/inngest/inngest/pkg/authn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestMCPToolsMatchGeneratedContractWithCompatibilityTools(t *testing.T) {
	handler := NewMCPHandler(nil, nil, 0, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	tools := listMCPTools(t, handler)

	expected := map[string]struct{}{
		"grep_docs":            {},
		"read_doc":             {},
		"list_docs":            {},
		"send_event":           {},
		"get_run_status":       {},
		"poll_run_status":      {},
		"invoke_function_sync": {},
	}
	generated := map[string]struct{}{}
	for _, endpoint := range apiv2endpoint.Discover() {
		if _, unsupported := unsupportedDevServerMCPMethods[endpoint.MethodName]; unsupported {
			continue
		}
		expected[endpoint.ToolName] = struct{}{}
		generated[endpoint.ToolName] = struct{}{}
	}

	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
		if tool.Name == "pause_functions" || tool.Name == "resume_functions" {
			require.True(t, tool.Annotations.IdempotentHint)
			require.False(t, tool.Annotations.ReadOnlyHint)
			require.ElementsMatch(t, []any{"appId", "functionIds"}, tool.InputSchema["required"])
		}
		if _, ok := generated[tool.Name]; ok {
			require.IsType(t, []any{}, tool.InputSchema["required"], tool.Name)
			properties := tool.InputSchema["properties"].(map[string]any)
			require.NotContains(t, properties, "env", tool.Name)
		}
	}
	require.Len(t, names, len(expected))
	for name := range expected {
		require.Contains(t, names, name)
	}
	require.Contains(t, names, "list_functions")
	require.Contains(t, names, "get_account_usage")
	require.Contains(t, names, "invoke_function")
	require.Contains(t, names, "create_replay")
	require.Contains(t, names, "pause_function")
	require.Contains(t, names, "create_cancellation")
	require.Contains(t, names, "resume_function")
	require.Contains(t, names, "pause_functions")
	require.Contains(t, names, "resume_functions")
	require.Contains(t, names, "list_events")
	require.Contains(t, names, "get_event")
	require.Contains(t, names, "list_functions")
	require.Contains(t, names, "list_env_functions")
	require.Contains(t, names, "submit_feedback")
	require.NotContains(t, names, "update_webhook")
	require.NotContains(t, names, "archive_function")
	require.NotContains(t, names, "unarchive_function")
	require.NotContains(t, names, "delete_app")
	require.NotContains(t, names, "list_compute_logs")
	for method := range unsupportedDevServerMCPMethods {
		// The dev server keeps its older send_event tool for eventIdSeed support.
		if method == "SendEvent" {
			continue
		}
		require.NotContains(t, names, apiv2endpoint.ToolName(method))
	}

	titles := map[string]string{}
	descriptions := map[string]string{}
	for _, tool := range tools {
		titles[tool.Name] = tool.Title
		descriptions[tool.Name] = tool.Description
	}
	require.Equal(t, "Search documentation", titles["grep_docs"])
	require.Equal(t, "Read documentation", titles["read_doc"])
	require.Equal(t, "List documentation", titles["list_docs"])
	for _, name := range []string{
		"send_event",
		"get_run_status",
		"poll_run_status",
		"invoke_function_sync",
	} {
		require.Contains(t, strings.ToLower(titles[name]), "deprecated", name)
		require.Contains(t, strings.ToLower(descriptions[name]), "deprecated", name)
	}
}

func TestSandboxMethodsExcludedFromDevServerMCP(t *testing.T) {
	discovered := map[string]struct{}{}
	for _, endpoint := range apiv2endpoint.Discover() {
		discovered[endpoint.MethodName] = struct{}{}
	}

	for _, method := range []string{
		"CreateSandbox",
		"ListSandboxes",
		"GetSandbox",
		"DestroySandbox",
		"ExecSandbox",
		"StreamSandboxLogs",
		"WriteSandboxFile",
		"ReadSandboxFile",
		"StartSandboxProcess",
		"ListSandboxProcesses",
		"GetSandboxProcess",
		"SignalSandboxProcess",
		"WaitSandboxProcess",
		"GetSandboxProcessOutput",
		"StreamSandboxProcessOutput",
	} {
		require.Contains(t, discovered, method)
		require.Contains(t, unsupportedDevServerMCPMethods, method)
	}
}

func TestMCPRoutesDoNotCaptureSetupPage(t *testing.T) {
	router := chi.NewRouter()
	AddMCPRoute(router, nil, nil, 0, nil)
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})

	req := httptest.NewRequest(http.MethodGet, "/mcp/setup", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusTeapot, recorder.Code)
}

func TestMCPOperations(t *testing.T) {
	handler := newMCPHandler(nil, nil, 0, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v2/operations", nil)
	recorder := httptest.NewRecorder()

	handler.Operations(recorder, req)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "*", recorder.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "public, max-age=300, stale-while-revalidate=3600", recorder.Header().Get("Cache-Control"))

	var response operationsResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))

	operations := map[string]apiv2operations.Operation{}
	for _, operation := range response.Data.Operations {
		operations[operation.MCP.Name] = operation
	}

	getRun := operations["get_run"]
	require.Equal(t, "GetFunctionRun", getRun.ID)
	require.Equal(t, "GET", getRun.HTTP.Method)
	require.Equal(t, "get-function-run", getRun.CLI.Command)
	cancellation := operations["create_cancellation"]
	require.Equal(t, "CreateCancellation", cancellation.ID)
	require.Equal(t, "POST", cancellation.HTTP.Method)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/cancellations", cancellation.HTTP.Path)
	require.Equal(t, "create-cancellation", cancellation.CLI.Command)
	pause := operations["pause_function"]
	require.Equal(t, "PauseFunction", pause.ID)
	require.Equal(t, "POST", pause.HTTP.Method)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/pause", pause.HTTP.Path)
	require.Equal(t, "pause-function", pause.CLI.Command)
	resume := operations["resume_function"]
	require.Equal(t, "ResumeFunction", resume.ID)
	require.Equal(t, "POST", resume.HTTP.Method)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/resume", resume.HTTP.Path)
	require.Equal(t, "resume-function", resume.CLI.Command)

	for _, action := range []struct{ method, name string }{{"PauseFunctions", "pause"}, {"ResumeFunctions", "resume"}} {
		op := operations[action.name+"_functions"]
		require.Equal(t, action.method, op.ID)
		require.Equal(t, "POST", op.HTTP.Method)
		require.Equal(t, "/apps/{app_id}/functions/"+action.name, op.HTTP.Path)
		require.Equal(t, action.name+"-functions", op.CLI.Command)
	}

	grepDocs := operations["grep_docs"]
	require.Equal(t, "mcp.grep_docs", grepDocs.ID)
	require.Nil(t, grepDocs.HTTP)
	require.Nil(t, grepDocs.CLI)
}

func TestMCPBrowserRequests(t *testing.T) {
	handler := NewMCPHandler(nil, nil, 0, nil)
	body := `{
		"jsonrpc":"2.0",
		"id":1,
		"method":"initialize",
		"params":{
			"protocolVersion":"2025-06-18",
			"capabilities":{},
			"clientInfo":{"name":"test","version":"1.0.0"}
		}
	}`

	for _, tt := range []struct {
		name       string
		path       string
		wantStatus int
	}{
		{name: "MCP endpoint", path: "/mcp", wantStatus: http.StatusOK},
		{name: "other endpoint", path: "/other", wantStatus: http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(body))
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://example.com")
			req.Header.Set("Sec-Fetch-Site", "cross-site")
			recorder := httptest.NewRecorder()

			handler.ServeHTTP(recorder, req)

			require.Equal(t, tt.wantStatus, recorder.Code)
		})
	}
}

func TestMCPNotImplementedIsToolError(t *testing.T) {
	handler := &MCPHandler{v2: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(`{"errors":[{"code":"not_implemented","message":"Sessions not implemented in OSS"}]}`))
	})}
	req := httptest.NewRequest(http.MethodGet, "/api/v2/sessions", nil)

	result, err := handler.executeV2(context.Background(), apiv2endpoint.Endpoint{}, req)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "HTTP 501")
	require.Equal(t, map[string]any{
		"errors": []any{map[string]any{
			"code":    "not_implemented",
			"message": "Sessions not implemented in OSS",
		}},
	}, result.StructuredContent)
}

func TestMCPExecuteV2RequiresCallerAuthorization(t *testing.T) {
	const signingKey = "signkey-test-abc123def456"

	for _, tc := range []struct {
		name          string
		authorization string
		wantStatus    int
		wantCall      bool
	}{
		{name: "missing credentials are not elevated", wantStatus: http.StatusUnauthorized},
		{name: "caller credentials are forwarded", authorization: "Bearer " + signingKey, wantStatus: http.StatusOK, wantCall: true},
		{name: "invalid caller credentials are rejected", authorization: "Bearer signkey-test-wrongkey123", wantStatus: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protectedHandlerCalled := false
			trustedSigningKey := signingKey
			v2 := authn.SigningKeyMiddleware(&trustedSigningKey)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				protectedHandlerCalled = true
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			handler := &MCPHandler{v2: v2}
			req := httptest.NewRequest(http.MethodGet, "/api/v2/test", nil)
			if tc.authorization != "" {
				req.Header.Set("Authorization", tc.authorization)
			}

			result, err := handler.executeV2(context.Background(), apiv2endpoint.Endpoint{}, req)

			require.NoError(t, err)
			require.Equal(t, tc.wantCall, protectedHandlerCalled)
			require.Equal(t, tc.wantStatus == http.StatusUnauthorized, result.IsError)
			if tc.wantStatus == http.StatusUnauthorized {
				require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "HTTP 401")
			} else {
				require.Equal(t, map[string]any{"ok": true}, result.StructuredContent)
			}
		})
	}
}

func TestMCPToolCallsForwardCallerAuthorization(t *testing.T) {
	const signingKey = "signkey-test-abc123def456"

	for _, tc := range []struct {
		name          string
		authorization string
		wantCall      bool
	}{
		{name: "missing credentials are rejected"},
		{name: "caller credentials are forwarded", authorization: "Bearer " + signingKey, wantCall: true},
		{name: "invalid credentials are rejected", authorization: "Bearer signkey-test-wrongkey123"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protectedHandlerCalled := false
			trustedSigningKey := signingKey
			v2 := authn.SigningKeyMiddleware(&trustedSigningKey)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				protectedHandlerCalled = true
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			handler := NewMCPHandler(nil, nil, 0, v2)
			call := func(body, sessionID, authorization string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
				req.Header.Set("Accept", "application/json, text/event-stream")
				req.Header.Set("Content-Type", "application/json")
				if sessionID != "" {
					req.Header.Set("Mcp-Session-Id", sessionID)
				}
				if authorization != "" {
					req.Header.Set("Authorization", authorization)
				}
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
				return recorder
			}

			initialize := call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1.0.0"}}}`, "", "")
			require.Equal(t, http.StatusOK, initialize.Code)
			sessionID := initialize.Header().Get("Mcp-Session-Id")
			require.NotEmpty(t, sessionID)
			require.Less(t, call(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID, "").Code, http.StatusBadRequest)

			toolCall := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_functions","arguments":{"appId":"test-app"}}}`, sessionID, tc.authorization)
			require.Equal(t, http.StatusOK, toolCall.Code)
			require.Equal(t, tc.wantCall, protectedHandlerCalled)
			if tc.wantCall {
				require.Contains(t, toolCall.Body.String(), `"ok":true`)
			} else {
				require.Contains(t, toolCall.Body.String(), "HTTP 401")
			}
		})
	}
}

type listedMCPTool struct {
	Name        string              `json:"name"`
	Title       string              `json:"title"`
	Description string              `json:"description"`
	InputSchema map[string]any      `json:"inputSchema"`
	Annotations mcp.ToolAnnotations `json:"annotations"`
}

func listMCPTools(t *testing.T, handler http.Handler) []listedMCPTool {
	t.Helper()

	call := func(body, sessionID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder
	}

	initialize := call(`{
		"jsonrpc":"2.0",
		"id":1,
		"method":"initialize",
		"params":{
			"protocolVersion":"2025-06-18",
			"capabilities":{},
			"clientInfo":{"name":"test","version":"1.0.0"}
		}
	}`, "")
	require.Equal(t, http.StatusOK, initialize.Code)
	var initializeResponse struct {
		Result struct {
			Capabilities struct {
				Tools map[string]any `json:"tools"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(initialize.Body.Bytes(), &initializeResponse))
	require.NotNil(t, initializeResponse.Result.Capabilities.Tools)
	require.NotContains(t, initializeResponse.Result.Capabilities.Tools, "listChanged")
	sessionID := initialize.Header().Get("Mcp-Session-Id")
	require.NotEmpty(t, sessionID)

	initialized := call(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID)
	require.Less(t, initialized.Code, http.StatusBadRequest)
	recorder := call(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, sessionID)
	require.Equal(t, http.StatusOK, recorder.Code)

	var response struct {
		Result struct {
			Tools []listedMCPTool `json:"tools"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	return response.Result.Tools
}

func TestMCPEventReadCalls(t *testing.T) {
	calls := []string{}
	handler := NewMCPHandler(nil, nil, 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "payload", r.URL.Query().Get("include"))
		calls = append(calls, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"id":"01J00000000000000000000000","name":"order/placed","payload":{"name":"order/placed","data":{"ok":true}}}}`))
	}))
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "event-test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	require.NoError(t, err)
	defer session.Close()
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"list_events", map[string]any{"include": []string{"payload"}, "name": []string{"order/placed"}}},
		{"get_event", map[string]any{"include": []string{"payload"}, "eventId": "01J00000000000000000000000"}},
	} {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		require.NoError(t, err)
		require.False(t, result.IsError)
		data := result.StructuredContent.(map[string]any)["data"].(map[string]any)
		require.Equal(t, "01J00000000000000000000000", data["id"])
		require.Equal(t, true, data["payload"].(map[string]any)["data"].(map[string]any)["ok"])
	}
	require.Equal(t, []string{"/api/v2/events", "/api/v2/events/01J00000000000000000000000"}, calls)
}

func TestMCPFeedbackPointsToCloud(t *testing.T) {
	handler, err := ossv2.NewHTTPHandler(t.Context(), ossv2.ServiceOptions{}, ossv2.HTTPHandlerOptions{}, apiv2base.NewBase())
	require.NoError(t, err)
	srv := httptest.NewServer(NewMCPHandler(nil, nil, 0, handler))
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "feedback-test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	require.NoError(t, err)
	defer session.Close()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "submit_feedback", Arguments: map[string]any{"feedback": "More examples"},
	})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "Inngest Cloud")
	require.Contains(t, result.Content[0].(*mcp.TextContent).Text, "inngest api --prod submit-feedback --feedback")
}

func TestMCPListEnvFunctionsCall(t *testing.T) {
	var gotPath, gotQuery string
	handler := NewMCPHandler(nil, nil, 0, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"planner","app":{"id":"agents"},"metadata":{"type":"agent"}}],"page":{"hasMore":false,"limit":20}}`))
	}))
	srv := httptest.NewServer(handler)
	defer srv.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "functions-test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	require.NoError(t, err)
	defer session.Close()

	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_env_functions", Arguments: map[string]any{"metadataType": "agent"}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	data := result.StructuredContent.(map[string]any)["data"].([]any)
	require.Equal(t, "agents", data[0].(map[string]any)["app"].(map[string]any)["id"])
	require.Equal(t, "/api/v2/functions", gotPath)
	require.Equal(t, "metadataType=agent", gotQuery)
}
