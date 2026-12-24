package apiv2mcp

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/inngest/inngest/pkg/api/v2/apiv2endpoint"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestGetAccountUsageTool(t *testing.T) {
	endpoint := endpointByMethod(t, "GetAccountUsage")
	tool := Tool(endpoint)
	require.Equal(t, "get_account_usage", tool.Name)
	require.True(t, tool.Annotations.ReadOnlyHint)
	require.True(t, tool.Annotations.IdempotentHint)
	require.False(t, *tool.Annotations.DestructiveHint)
	require.Empty(t, InputSchema(endpoint)["required"])

	req, err := Request(t.Context(), endpoint, nil, Options{BasePath: "/v2", EnvHeader: "X-Inngest-Env"})
	require.NoError(t, err)
	require.Equal(t, http.MethodGet, req.Method)
	require.Equal(t, "/v2/account/usage", req.URL.Path)
	require.Empty(t, req.Header.Get("X-Inngest-Env"))
	require.Empty(t, req.URL.RawQuery)
	body, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Empty(t, body)
}

func TestRequest(t *testing.T) {
	endpoint := endpointByMethod(t, "InvokeFunction")
	req, err := Request(context.Background(), endpoint, map[string]any{
		"env":            "branch-a",
		"appId":          "my app",
		"functionId":     "hello/world",
		"data":           map[string]any{"message": "hi"},
		"idempotencyKey": "idem-1",
	}, Options{EnvHeader: "X-Inngest-Env"})
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, req.Method)
	require.Equal(t, "/api/v2/apps/my%20app/functions/hello%2Fworld/invoke", req.URL.EscapedPath())
	require.Equal(t, "branch-a", req.Header.Get("X-Inngest-Env"))

	var body map[string]any
	require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
	require.Equal(t, map[string]any{
		"data":           map[string]any{"message": "hi"},
		"idempotencyKey": "idem-1",
	}, body)
	require.False(t, Tool(endpoint).Annotations.IdempotentHint)
}

func TestWebhookRequestsUseCanonicalPath(t *testing.T) {
	for _, tc := range []struct{ method, httpMethod string }{
		{"CreateWebhook", http.MethodPost},
		{"ListWebhooks", http.MethodGet},
	} {
		t.Run(tc.method, func(t *testing.T) {
			endpoint := endpointByMethod(t, tc.method)
			req, err := Request(t.Context(), endpoint, map[string]any{"env": "production"}, Options{EnvHeader: "X-Inngest-Env"})
			require.NoError(t, err)
			require.Equal(t, tc.httpMethod, req.Method)
			require.Equal(t, "/api/v2/webhooks", req.URL.Path)
			require.Equal(t, "production", req.Header.Get("X-Inngest-Env"))
		})
	}
}

func TestFunctionStateActionRequest(t *testing.T) {
	for _, action := range []struct{ method, name string }{{"PauseFunction", "pause"}, {"ResumeFunction", "resume"}, {"ArchiveFunction", "archive"}, {"UnarchiveFunction", "unarchive"}} {
		t.Run(action.name, func(t *testing.T) {
			endpoint := endpointByMethod(t, action.method)
			req, err := Request(t.Context(), endpoint, map[string]any{
				"appId": "my app", "functionId": "hello/world", "env": "branch-a",
			}, Options{EnvHeader: "X-Inngest-Env"})
			require.NoError(t, err)
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "branch-a", req.Header.Get("X-Inngest-Env"))
			require.Equal(t, "/api/v2/apps/my%20app/functions/hello%2Fworld/"+action.name, req.URL.EscapedPath())
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Empty(t, body)
			require.Empty(t, req.URL.RawQuery)
			schema := InputSchema(endpoint)
			require.ElementsMatch(t, []string{"appId", "functionId"}, schema["required"])
			require.Len(t, schema["properties"], 3)
			tool := Tool(endpoint)
			require.Equal(t, action.name+"_function", tool.Name)
			require.NotNil(t, tool.Annotations.DestructiveHint)
			require.False(t, *tool.Annotations.DestructiveHint)
			require.True(t, tool.Annotations.IdempotentHint)
			require.False(t, tool.Annotations.ReadOnlyHint)
		})
	}
}

func TestReplayTool(t *testing.T) {
	endpoint := endpointByMethod(t, "CreateReplay")
	tool := Tool(endpoint)
	require.Equal(t, "create_replay", tool.Name)
	require.False(t, tool.Annotations.ReadOnlyHint)
	require.False(t, tool.Annotations.IdempotentHint)
	require.True(t, *tool.Annotations.DestructiveHint)
	schema := tool.InputSchema.(map[string]any)
	require.ElementsMatch(t, []string{"appId", "name", "functionId", "from", "until", "statuses"}, schema["required"])
	properties := schema["properties"].(map[string]any)
	functionID := properties["functionId"].(map[string]any)
	require.Equal(t, "string", functionID["type"])
	statuses := properties["statuses"].(map[string]any)
	require.Equal(t, "array", statuses["type"])
	require.Equal(t, []string{"ALL", "COMPLETED", "FAILED", "CANCELLED", "SKIPPED_PAUSED"}, statuses["items"].(map[string]any)["enum"])
	for _, field := range []string{"from", "until"} {
		timestamp := properties[field].(map[string]any)
		require.Equal(t, "string", timestamp["type"])
		require.Equal(t, "date-time", timestamp["format"])
	}

	var gotMethod, gotPath, gotQuery, gotEnv string
	var gotBody map[string]any
	result, err := call(t.Context(), &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Arguments: json.RawMessage(`{
			"env":"branch-a","appId":"my-app","name":"Replay orders","functionId":"orders-created",
			"statuses":["FAILED","SKIPPED_PAUSED"],"from":"2026-01-01T00:00:00Z","until":"2026-01-02T00:00:00Z"
		}`)},
	}, endpoint, Options{
		BasePath: "/v2", EnvHeader: "X-Inngest-Env",
		Execute: func(_ context.Context, _ apiv2endpoint.Endpoint, req *http.Request) (*mcp.CallToolResult, error) {
			gotMethod, gotPath, gotQuery = req.Method, req.URL.Path, req.URL.RawQuery
			gotEnv = req.Header.Get("X-Inngest-Env")
			require.NoError(t, json.NewDecoder(req.Body).Decode(&gotBody))
			return ToolResult(map[string]any{"id": "replay-id"}, "created replay"), nil
		},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, map[string]any{"id": "replay-id"}, result.StructuredContent)
	require.Equal(t, http.MethodPost, gotMethod)
	require.Equal(t, "/v2/apps/my-app/functions/orders-created/replays", gotPath)
	require.Empty(t, gotQuery)
	require.Equal(t, "branch-a", gotEnv)
	require.Equal(t, map[string]any{
		"name":     "Replay orders",
		"statuses": []any{"FAILED", "SKIPPED_PAUSED"},
		"from":     "2026-01-01T00:00:00Z", "until": "2026-01-02T00:00:00Z",
	}, gotBody)
}

func TestSendEventRequest(t *testing.T) {
	endpoint := endpointByMethod(t, "SendEvent")
	req, err := Request(context.Background(), endpoint, map[string]any{
		"env":  "branch-a",
		"name": "app/user.created",
		"data": map[string]any{"userId": "user-1"},
		"id":   "event-1",
	}, Options{EnvHeader: "X-Inngest-Env"})
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, req.Method)
	require.Equal(t, "/api/v2/events", req.URL.Path)
	require.Equal(t, "branch-a", req.Header.Get("X-Inngest-Env"))

	var body map[string]any
	require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
	require.Equal(t, map[string]any{
		"name": "app/user.created",
		"data": map[string]any{"userId": "user-1"},
		"id":   "event-1",
	}, body)

	schema := InputSchema(endpoint)
	require.ElementsMatch(t, []string{"name"}, schema["required"])
}

func TestInputSchema(t *testing.T) {
	endpoint := endpointByMethod(t, "InvokeFunction")
	schema := InputSchema(endpoint)
	properties := schema["properties"].(map[string]any)
	require.Contains(t, properties, "env")
	require.Equal(
		t,
		"Environment slug. Required for environment-specific tools when the credential can access all environments.",
		properties["env"].(map[string]any)["description"],
	)
	require.Contains(t, properties, "appId")
	require.Contains(t, properties, "functionId")
	require.Contains(t, properties, "data")
	require.ElementsMatch(t, []string{"appId", "functionId"}, schema["required"])
}

func TestInputSchemaUsesOpenAPIEnumValues(t *testing.T) {
	schema := InputSchema(endpointByMethod(t, "ListRuns"))
	properties := schema["properties"].(map[string]any)
	include := properties["include"].(map[string]any)
	items := include["items"].(map[string]any)
	require.Equal(t, []string{"output", "deferredFrom"}, items["enum"])
	require.NotContains(t, items["enum"], "deferred_from")
}

func TestInputSchemaMarksDeprecatedFields(t *testing.T) {
	endpoint := endpointByMethod(t, "GetFunctionTrace")
	properties := InputSchema(endpoint)["properties"].(map[string]any)

	require.Equal(t, true, properties["includeOutput"].(map[string]any)["deprecated"])
	require.NotContains(t, properties["include"].(map[string]any), "deprecated")
}

func TestToolAnnotations(t *testing.T) {
	for _, tt := range []struct {
		method      string
		readOnly    bool
		destructive bool
		openWorld   bool
	}{
		{method: "GetFunctions", readOnly: true, destructive: false, openWorld: false},
		{method: "ListFunctions", readOnly: true, destructive: false, openWorld: false},
		{method: "QueryInsights", readOnly: true, destructive: false, openWorld: false},
		{method: "WaitSandboxProcess", readOnly: true, destructive: false, openWorld: false},
		{method: "SendEvent", readOnly: false, destructive: true, openWorld: true},
		{method: "InvokeFunction", readOnly: false, destructive: true, openWorld: true},
		{method: "Rerun", readOnly: false, destructive: true, openWorld: true},
		{method: "CreateReplay", readOnly: false, destructive: true, openWorld: true},
		{method: "SyncApp", readOnly: false, destructive: true, openWorld: true},
		{method: "CancelRun", readOnly: false, destructive: true, openWorld: false},
		{method: "UpdateWebhook", readOnly: false, destructive: true, openWorld: false},
		{method: "DeleteApp", readOnly: false, destructive: true, openWorld: false},
		{method: "CreateEnv", readOnly: false, destructive: false, openWorld: false},
		{method: "CreateWebhook", readOnly: false, destructive: false, openWorld: false},
		{method: "CreateScore", readOnly: false, destructive: false, openWorld: false},
		{method: "CreateSandboxSnapshot", readOnly: false, destructive: false, openWorld: false},
		{method: "SubmitFeedback", readOnly: false, destructive: false, openWorld: true},
		{method: "PauseFunction", readOnly: false, destructive: false, openWorld: false},
		{method: "PauseFunctions", readOnly: false, destructive: false, openWorld: false},
		{method: "ResumeFunction", readOnly: false, destructive: false, openWorld: true},
		{method: "ResumeFunctions", readOnly: false, destructive: false, openWorld: true},
		{method: "ArchiveFunction", readOnly: false, destructive: false, openWorld: false},
		{method: "UnarchiveFunction", readOnly: false, destructive: false, openWorld: false},
	} {
		t.Run(tt.method, func(t *testing.T) {
			annotations := Tool(endpointByMethod(t, tt.method)).Annotations
			require.Equal(t, tt.readOnly, annotations.ReadOnlyHint)
			require.Equal(t, tt.destructive, *annotations.DestructiveHint)
			require.Equal(t, tt.openWorld, *annotations.OpenWorldHint)
		})
	}
}

func TestToolAnnotationsUnknownWrite(t *testing.T) {
	endpoint := endpointByMethod(t, "PauseFunction")
	endpoint.MethodName = "FutureWrite"
	annotations := Tool(endpoint).Annotations
	require.False(t, annotations.ReadOnlyHint)
	require.True(t, *annotations.DestructiveHint)
	require.True(t, *annotations.OpenWorldHint)
}

func TestToolOmitsEnvWithoutHeader(t *testing.T) {
	endpoint := endpointByMethod(t, "GetFunctions")
	schema := tool(endpoint, false).InputSchema.(map[string]any)
	properties := schema["properties"].(map[string]any)
	require.NotContains(t, properties, "env")

	req, err := Request(context.Background(), endpoint, map[string]any{
		"env":   "branch-a",
		"appId": "my-app",
	}, Options{})
	require.NoError(t, err)
	require.Empty(t, req.Header.Get("X-Inngest-Env"))
}

func TestCallPreservesIntegerArguments(t *testing.T) {
	endpoint := endpointByMethod(t, "GetFunctions")
	var gotQuery string
	result, err := call(context.Background(), &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{
			Arguments: json.RawMessage(`{"appId":"my-app","limit":1000000}`),
		},
	}, endpoint, Options{
		Execute: func(_ context.Context, _ apiv2endpoint.Endpoint, req *http.Request) (*mcp.CallToolResult, error) {
			gotQuery = req.URL.RawQuery
			return ToolResult(map[string]any{}, "{}"), nil
		},
	})

	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, "limit=1000000", gotQuery)
}

func TestEndpointInputsDoNotUseReservedEnvField(t *testing.T) {
	for _, endpoint := range apiv2endpoint.Discover() {
		require.Nil(t, endpoint.Input.Fields().ByJSONName("env"), endpoint.MethodName)
	}
}

func TestRegisterExcludesEndpoints(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	registered := Register(server, Options{
		Exclude: func(endpoint apiv2endpoint.Endpoint) bool {
			return endpoint.MethodName == "ListSessions"
		},
	})

	methods := make([]string, 0, len(registered))
	for _, endpoint := range registered {
		methods = append(methods, endpoint.MethodName)
	}
	require.NotContains(t, methods, "ListSessions")
	require.Contains(t, methods, "GetFunctions")
}

func endpointByMethod(t *testing.T, method string) apiv2endpoint.Endpoint {
	t.Helper()
	for _, endpoint := range apiv2endpoint.Discover() {
		if endpoint.MethodName == method {
			return endpoint
		}
	}
	t.Fatalf("endpoint %s not found", method)
	return apiv2endpoint.Endpoint{}
}

func TestCancellationTool(t *testing.T) {
	endpoint := endpointByMethod(t, "CreateCancellation")
	tool := Tool(endpoint)
	require.Equal(t, "create_cancellation", tool.Name)
	require.False(t, tool.Annotations.IdempotentHint)
	require.False(t, tool.Annotations.ReadOnlyHint)
	require.True(t, *tool.Annotations.DestructiveHint)
	schema := tool.InputSchema.(map[string]any)
	require.ElementsMatch(t, []string{"appId", "functionId", "from", "until"}, schema["required"])
	properties := schema["properties"].(map[string]any)
	for _, field := range []string{"appId", "functionId", "from", "until"} {
		require.Equal(t, "string", properties[field].(map[string]any)["type"])
	}
	for _, field := range []string{"from", "until"} {
		require.Equal(t, "date-time", properties[field].(map[string]any)["format"])
	}

	var method, path, query, env string
	var body map[string]any
	result, err := call(t.Context(), &mcp.CallToolRequest{
		Params: &mcp.CallToolParamsRaw{Arguments: json.RawMessage(`{
			"env":"branch-a","appId":"my app","functionId":"hello/world",
			"from":"2026-01-01T00:00:00Z","until":"2026-01-01T01:00:00Z","if":"event.data.cancel == true","name":"cleanup"
		}`)},
	}, endpoint, Options{
		BasePath:  "/v2",
		EnvHeader: "X-Inngest-Env",
		Execute: func(_ context.Context, _ apiv2endpoint.Endpoint, req *http.Request) (*mcp.CallToolResult, error) {
			method, path, query = req.Method, req.URL.EscapedPath(), req.URL.RawQuery
			env = req.Header.Get("X-Inngest-Env")
			require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
			return ToolResult(map[string]any{"id": "cancellation-id"}, "created cancellation"), nil
		},
	})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, map[string]any{"id": "cancellation-id"}, result.StructuredContent)
	require.Equal(t, http.MethodPost, method)
	require.Equal(t, "/v2/apps/my%20app/functions/hello%2Fworld/cancellations", path)
	require.Empty(t, query)
	require.Equal(t, "branch-a", env)
	require.Equal(t, map[string]any{
		"from":  "2026-01-01T00:00:00Z",
		"until": "2026-01-01T01:00:00Z",
		"if":    "event.data.cancel == true",
		"name":  "cleanup",
	}, body)
}

func TestEventReadTools(t *testing.T) {
	for _, tc := range []struct {
		method, name, path string
		args               map[string]any
	}{
		{"ListEvents", "list_events", "/api/v2/events", map[string]any{"name": []any{"order/placed", "order/paid"}, "include": []any{"payload"}, "limit": 5, "from": "2026-10-27T11:00:00Z", "until": "2026-10-27T12:00:00Z", "cursor": "01J00000000000000000000000"}},
		{"GetEvent", "get_event", "/api/v2/events/01J00000000000000000000000", map[string]any{"eventId": "01J00000000000000000000000", "include": []any{"payload"}}},
	} {
		endpoint := endpointByMethod(t, tc.method)
		tool := Tool(endpoint)
		require.Equal(t, tc.name, tool.Name)
		require.True(t, tool.Annotations.ReadOnlyHint)
		require.True(t, tool.Annotations.IdempotentHint)
		require.False(t, *tool.Annotations.DestructiveHint)
		schema := InputSchema(endpoint)
		include := schema["properties"].(map[string]any)["include"].(map[string]any)
		require.Equal(t, []string{"payload"}, include["items"].(map[string]any)["enum"])
		require.Contains(t, include["description"], "Payloads can contain personal data and be large, so request them only when needed.")
		require.Contains(t, include["description"], "Default CLI and MCP OAuth scopes include events:read:*, so agents can read payloads.")
		properties := schema["properties"].(map[string]any)
		if tc.method == "ListEvents" {
			require.Contains(t, properties["limit"].(map[string]any)["description"], "With include=payload the maximum and default are 5")
			require.Contains(t, properties["limit"].(map[string]any)["description"], "Events can be up to 5 MiB in Cloud (less on lower plans).")
			require.Contains(t, properties["name"].(map[string]any)["description"], "up to 20 names, with up to 256 characters each and no backslashes or control characters")
			require.Contains(t, properties["cursor"].(map[string]any)["description"], "ID of the last returned event from the previous response.")
			require.Contains(t, properties["from"].(map[string]any)["description"], "Defaults to one hour before until, or one hour before the current time if until is omitted.")
		} else {
			require.Contains(t, include["description"], "Events can be up to 5 MiB in Cloud (less on lower plans).")
			require.Contains(t, tool.Description, "Internal inngest/ events are not returned.")
		}
		req, err := Request(t.Context(), endpoint, tc.args, Options{})
		require.NoError(t, err)
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, tc.path, req.URL.Path)
		require.Equal(t, []string{"payload"}, req.URL.Query()["include"])
		if tc.method == "ListEvents" {
			require.Equal(t, []string{"order/placed", "order/paid"}, req.URL.Query()["name"])
			require.Equal(t, "5", req.URL.Query().Get("limit"))
			require.Equal(t, "2026-10-27T11:00:00Z", req.URL.Query().Get("from"))
			require.Equal(t, "2026-10-27T12:00:00Z", req.URL.Query().Get("until"))
			require.Equal(t, "01J00000000000000000000000", req.URL.Query().Get("cursor"))
		}
	}
}

func TestFunctionsPauseResumeRequest(t *testing.T) {
	for _, action := range []struct{ method, name string }{{"PauseFunctions", "pause"}, {"ResumeFunctions", "resume"}} {
		t.Run(action.name, func(t *testing.T) {
			endpoint := endpointByMethod(t, action.method)
			req, err := Request(t.Context(), endpoint, map[string]any{
				"appId": "my app", "functionIds": []string{"echo", "hello/world"},
			}, Options{})
			require.NoError(t, err)
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "/api/v2/apps/my%20app/functions/"+action.name, req.URL.EscapedPath())
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.JSONEq(t, `{"functionIds":["echo","hello/world"]}`, string(body))
			require.Empty(t, req.URL.RawQuery)
			require.ElementsMatch(t, []string{"appId", "functionIds"}, InputSchema(endpoint)["required"])
			tool := Tool(endpoint)
			require.Equal(t, action.name+"_functions", tool.Name)
			require.True(t, tool.Annotations.IdempotentHint)
			require.False(t, tool.Annotations.ReadOnlyHint)
		})
	}
}

func TestFeedbackTool(t *testing.T) {
	endpoint := endpointByMethod(t, "SubmitFeedback")
	tool := Tool(endpoint)
	require.Equal(t, "submit_feedback", tool.Name)
	require.Equal(t, "feedback:write:create", endpoint.AuthzPermission)
	require.False(t, tool.Annotations.ReadOnlyHint)
	require.False(t, tool.Annotations.IdempotentHint)
	require.Contains(t, tool.Description, "user has asked to share")
	require.ElementsMatch(t, []string{"feedback"}, InputSchema(endpoint)["required"])
	req, err := Request(t.Context(), endpoint, map[string]any{"feedback": "More examples", "operation": "get_run"}, Options{BasePath: "/v2"})
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, req.Method)
	require.Equal(t, "/v2/feedback", req.URL.Path)
	var body map[string]any
	require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
	require.Equal(t, map[string]any{"feedback": "More examples", "operation": "get_run"}, body)
}

func TestUpdateWebhookTool(t *testing.T) {
	endpoint := endpointByMethod(t, "UpdateWebhook")
	tool := Tool(endpoint)
	require.Equal(t, "update_webhook", tool.Name)
	require.False(t, tool.Annotations.ReadOnlyHint)
	require.True(t, tool.Annotations.IdempotentHint)
	require.True(t, *tool.Annotations.DestructiveHint)
	require.Equal(t, []string{"id"}, InputSchema(endpoint)["required"])

	for _, tc := range []struct {
		name, body string
		fields     map[string]any
	}{
		{"name only", `{"name":"Renamed"}`, map[string]any{"name": "Renamed"}},
		{"transform only", `{"transform":"return evt;"}`, map[string]any{"transform": "return evt;"}},
		{"response only", `{"response":"function respond() { return {status: 200, body: 'ok'}; }"}`, map[string]any{"response": "function respond() { return {status: 200, body: 'ok'}; }"}},
		{"all fields", `{"name":"Renamed","transform":"return evt;","response":"function respond() { return {status: 200, body: 'ok'}; }"}`, map[string]any{"name": "Renamed", "transform": "return evt;", "response": "function respond() { return {status: 200, body: 'ok'}; }"}},
		{"empty name", `{"name":""}`, map[string]any{"name": ""}},
		{"empty transform", `{"transform":""}`, map[string]any{"transform": ""}},
		{"empty response", `{"response":""}`, map[string]any{"response": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.fields["id"] = "11111111-1111-1111-1111-111111111111"
			tc.fields["env"] = "production"
			req, err := Request(t.Context(), endpoint, tc.fields, Options{BasePath: "/v2", EnvHeader: "X-Inngest-Env"})
			require.NoError(t, err)
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "/v2/webhooks/11111111-1111-1111-1111-111111111111", req.URL.Path)
			require.Equal(t, "production", req.Header.Get("X-Inngest-Env"))
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.JSONEq(t, tc.body, string(body))
			require.Empty(t, req.URL.RawQuery)
		})
	}
}

func TestComputeUploadTools(t *testing.T) {
	for _, method := range []string{"CreateBuild", "CreateDeploy"} {
		t.Run(method, func(t *testing.T) {
			tool := Tool(endpointByMethod(t, method))
			schema := tool.InputSchema.(map[string]any)
			required := []string{"name", "tag", "architecture", "uploadSizeBytes", "uploadSha256"}
			if method == "CreateDeploy" {
				required = append(required, "config")
			}
			require.ElementsMatch(t, required, schema["required"])
			properties := schema["properties"].(map[string]any)
			require.Contains(t, properties["tag"].(map[string]any)["description"], "Tag only")
			require.Contains(t, properties["uploadSha256"].(map[string]any)["description"], "without a sha256: prefix")
			require.Contains(t, tool.Description, "After the PUT succeeds")
			require.Contains(t, tool.Description, "uploadHeaders")
			if method == "CreateDeploy" {
				require.Contains(t, tool.Description, "data.sync.status")
			}

			encoded, err := json.Marshal(schema)
			require.NoError(t, err)
			var input jsonschema.Schema
			require.NoError(t, json.Unmarshal(encoded, &input))
			resolved, err := input.Resolve(nil)
			require.NoError(t, err)

			// Keep the example callers see consistent with the generated schema.
			_, example, ok := strings.Cut(tool.Description, "Example: ")
			require.True(t, ok)
			example, _, ok = strings.Cut(example, ". Use the actual size")
			require.True(t, ok)
			var args map[string]any
			require.NoError(t, json.Unmarshal([]byte(example), &args))
			require.NoError(t, resolved.Validate(args))

			for _, field := range required {
				t.Run("missing "+field, func(t *testing.T) {
					missing := maps.Clone(args)
					delete(missing, field)
					err := resolved.Validate(missing)
					require.ErrorContains(t, err, field)
				})
			}
			for _, tc := range []struct {
				name, field string
				value       any
			}{
				{"image reference as tag", "tag", "hello-compute:local"},
				{"registry URL as tag", "tag", "registry.example.com/hello-compute:local"},
				{"empty tag", "tag", ""},
				{"uppercase tag", "tag", "Local"},
				{"tag too long", "tag", strings.Repeat("a", 129)},
				{"wrong architecture", "architecture", "arm64"},
				{"zero bytes", "uploadSizeBytes", 0},
				{"negative bytes", "uploadSizeBytes", -1},
				{"upload too large", "uploadSizeBytes", 5368709121},
				{"fractional bytes", "uploadSizeBytes", 1.5},
				{"digest prefix", "uploadSha256", "sha256:" + strings.Repeat("a", 64)},
				{"uppercase digest", "uploadSha256", strings.Repeat("A", 64)},
				{"short digest", "uploadSha256", strings.Repeat("a", 63)},
				{"nonhex digest", "uploadSha256", strings.Repeat("g", 64)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					invalid := maps.Clone(args)
					invalid[tc.field] = tc.value
					require.ErrorContains(t, resolved.Validate(invalid), tc.field)
				})
			}
			for _, size := range []int64{1, 5368709120} {
				valid := maps.Clone(args)
				valid["uploadSizeBytes"] = size
				valid["tag"] = "v1._-" + strings.Repeat("a", 123)
				require.NoError(t, resolved.Validate(valid))
			}
		})
	}
}

func TestListFunctionsTool(t *testing.T) {
	endpoint := endpointByMethod(t, "ListFunctions")
	tool := Tool(endpoint)
	require.Equal(t, "list_env_functions", tool.Name)
	require.True(t, tool.Annotations.ReadOnlyHint)
	require.True(t, tool.Annotations.IdempotentHint)
	require.False(t, *tool.Annotations.DestructiveHint)

	properties := InputSchema(endpoint)["properties"].(map[string]any)
	require.NotContains(t, properties, "appId")
	require.Contains(t, properties["metadataType"].(map[string]any)["description"], "metadata.type equals this value")
	require.Contains(t, properties["archived"].(map[string]any)["description"], "archived functions instead of active")

	req, err := Request(t.Context(), endpoint, map[string]any{
		"env": "branch-a", "metadataType": "agent", "archived": true, "limit": 50, "cursor": "11111111-1111-1111-1111-111111111111",
	}, Options{EnvHeader: "X-Inngest-Env"})
	require.NoError(t, err)
	require.Equal(t, http.MethodGet, req.Method)
	require.Equal(t, "true", req.URL.Query().Get("archived"))
	require.Equal(t, "/api/v2/functions", req.URL.Path)
	require.Equal(t, "branch-a", req.Header.Get("X-Inngest-Env"))
	require.Equal(t, "agent", req.URL.Query().Get("metadataType"))
	require.Equal(t, "50", req.URL.Query().Get("limit"))
	require.Equal(t, "11111111-1111-1111-1111-111111111111", req.URL.Query().Get("cursor"))
}
