package apiv2endpoint

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDiscover(t *testing.T) {
	endpoints := Discover()
	require.NotEmpty(t, endpoints)

	byMethod := map[string]Endpoint{}
	toolNames := map[string]string{}
	for _, endpoint := range endpoints {
		byMethod[endpoint.MethodName] = endpoint
		if method, ok := toolNames[endpoint.ToolName]; ok {
			t.Fatalf("tool name %q is shared by %s and %s", endpoint.ToolName, method, endpoint.MethodName)
		}
		toolNames[endpoint.ToolName] = endpoint.MethodName
	}

	require.NotContains(t, byMethod, "_SchemaOnly")
	require.NotContains(t, byMethod, "CreatePartnerAccount")
	require.NotContains(t, byMethod, "FetchPartnerAccounts")
	require.NotContains(t, byMethod, "GetComputeAllowance")
	require.Contains(t, byMethod, "ListFunctionRuns")
	require.True(t, byMethod["ListRuns"].CommandNameExplicit)
	require.False(t, byMethod["ListFunctionRuns"].CommandNameExplicit)
	require.Equal(t, byMethod["ListRuns"].CommandName, byMethod["ListFunctionRuns"].CommandName)
	require.Equal(t, "list_envs", byMethod["FetchAccountEnvs"].ToolName)
	require.Equal(t, "get-account-envs", byMethod["FetchAccountEnvs"].CommandName)
	require.Equal(t, "get-account-usage", byMethod["GetAccountUsage"].CommandName)
	require.Equal(t, "get_account_usage", byMethod["GetAccountUsage"].ToolName)
	require.Equal(t, http.MethodGet, byMethod["GetAccountUsage"].HTTPMethod)
	require.Equal(t, "/account/usage", byMethod["GetAccountUsage"].Path)
	require.Equal(t, "accounts:read:usage", byMethod["GetAccountUsage"].AuthzPermission)
	require.Equal(t, "list_functions", byMethod["GetFunctions"].ToolName)
	require.Equal(t, "get_run", byMethod["GetFunctionRun"].ToolName)
	require.Equal(t, "get_run_trace", byMethod["GetFunctionTrace"].ToolName)
	require.Equal(t, http.MethodPost, byMethod["InvokeFunction"].HTTPMethod)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/invoke", byMethod["InvokeFunction"].Path)
	require.Equal(t, "functions:write:invoke", byMethod["InvokeFunction"].AuthzPermission)
	require.Equal(t, "functions:write:pause", byMethod["PauseFunction"].AuthzPermission)
	require.Equal(t, "pause-function", byMethod["PauseFunction"].CommandName)
	require.Equal(t, "pause_function", byMethod["PauseFunction"].ToolName)
	require.Equal(t, http.MethodPost, byMethod["PauseFunction"].HTTPMethod)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/pause", byMethod["PauseFunction"].Path)
	require.Empty(t, byMethod["PauseFunction"].Body)
	require.Equal(t, "runs:write:bulk_cancel", byMethod["CreateCancellation"].AuthzPermission)
	require.Equal(t, "create-cancellation", byMethod["CreateCancellation"].CommandName)
	require.Equal(t, "create_cancellation", byMethod["CreateCancellation"].ToolName)
	require.Equal(t, http.MethodPost, byMethod["CreateCancellation"].HTTPMethod)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/cancellations", byMethod["CreateCancellation"].Path)
	require.Equal(t, "*", byMethod["CreateCancellation"].Body)
	require.Equal(t, []string{"app_id", "function_id"}, byMethod["CreateCancellation"].PathParams)
	require.Equal(t, "functions:write:resume", byMethod["ResumeFunction"].AuthzPermission)
	require.Equal(t, "resume-function", byMethod["ResumeFunction"].CommandName)
	require.Equal(t, "resume_function", byMethod["ResumeFunction"].ToolName)
	require.Equal(t, http.MethodPost, byMethod["ResumeFunction"].HTTPMethod)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/resume", byMethod["ResumeFunction"].Path)
	require.Empty(t, byMethod["ResumeFunction"].Body)
	require.Equal(t, "functions:write:archive", byMethod["ArchiveFunction"].AuthzPermission)
	require.Equal(t, "archive-function", byMethod["ArchiveFunction"].CommandName)
	require.Equal(t, "archive_function", byMethod["ArchiveFunction"].ToolName)
	require.Equal(t, http.MethodPost, byMethod["ArchiveFunction"].HTTPMethod)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/archive", byMethod["ArchiveFunction"].Path)
	require.Empty(t, byMethod["ArchiveFunction"].Body)
	require.Equal(t, "functions:write:unarchive", byMethod["UnarchiveFunction"].AuthzPermission)
	require.Equal(t, "unarchive-function", byMethod["UnarchiveFunction"].CommandName)
	require.Equal(t, "unarchive_function", byMethod["UnarchiveFunction"].ToolName)
	require.Equal(t, http.MethodPost, byMethod["UnarchiveFunction"].HTTPMethod)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/unarchive", byMethod["UnarchiveFunction"].Path)
	require.Empty(t, byMethod["UnarchiveFunction"].Body)
	require.Equal(t, "runs:read:list", byMethod["ListRuns"].AuthzPermission)
	require.Equal(t, "runs:write:replay", byMethod["CreateReplay"].AuthzPermission)
	require.Equal(t, "create-replay", byMethod["CreateReplay"].CommandName)
	require.Equal(t, "create_replay", byMethod["CreateReplay"].ToolName)
	require.Equal(t, http.MethodPost, byMethod["CreateReplay"].HTTPMethod)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/replays", byMethod["CreateReplay"].Path)
	require.Equal(t, "*", byMethod["CreateReplay"].Body)
	require.Equal(t, "sandboxes:write:exec", byMethod["ExecSandbox"].AuthzPermission)
	require.Equal(t, "send-event", byMethod["SendEvent"].CommandName)
	require.Equal(t, "send_event", byMethod["SendEvent"].ToolName)
	require.Equal(t, http.MethodPost, byMethod["SendEvent"].HTTPMethod)
	require.Equal(t, "/events", byMethod["SendEvent"].Path)
	require.Equal(t, "events:write:send", byMethod["SendEvent"].AuthzPermission)
}

func TestEventReadCatalog(t *testing.T) {
	byMethod := map[string]Endpoint{}
	for _, endpoint := range Discover() {
		byMethod[endpoint.MethodName] = endpoint
	}
	for _, tc := range []struct{ method, command, tool, path, permission string }{
		{"ListEvents", "list-events", "list_events", "/events", "events:read:list"},
		{"GetEvent", "get-event", "get_event", "/events/{event_id}", "events:read:get"},
	} {
		endpoint := byMethod[tc.method]
		require.Equal(t, tc.command, endpoint.CommandName)
		require.Equal(t, tc.tool, endpoint.ToolName)
		require.Equal(t, http.MethodGet, endpoint.HTTPMethod)
		require.Equal(t, tc.path, endpoint.Path)
		require.Equal(t, tc.permission, endpoint.AuthzPermission)
		require.Equal(t, []string{"payload"}, FieldEnum(endpoint.Input.Fields().ByName("include")))
	}
}

func TestFunctionsPauseResumeCatalog(t *testing.T) {
	byMethod := map[string]Endpoint{}
	for _, endpoint := range Discover() {
		byMethod[endpoint.MethodName] = endpoint
	}
	for _, tc := range []struct{ method, action string }{
		{"PauseFunctions", "pause"},
		{"ResumeFunctions", "resume"},
	} {
		endpoint := byMethod[tc.method]
		require.Equal(t, "functions:write:"+tc.action, endpoint.AuthzPermission)
		require.Equal(t, tc.action+"-functions", endpoint.CommandName)
		require.Equal(t, tc.action+"_functions", endpoint.ToolName)
		require.Equal(t, http.MethodPost, endpoint.HTTPMethod)
		require.Equal(t, "/apps/{app_id}/functions/"+tc.action, endpoint.Path)
		require.Equal(t, "*", endpoint.Body)
		require.True(t, IsRequired(endpoint.Input.Fields().ByName("function_ids")))
	}
}

func TestAppSyncReadCatalog(t *testing.T) {
	byMethod := map[string]Endpoint{}
	for _, endpoint := range Discover() {
		byMethod[endpoint.MethodName] = endpoint
	}
	for _, tc := range []struct{ method, command, tool, path, permission string }{
		{"ListAppSyncs", "list-app-syncs", "list_app_syncs", "/apps/{app_id}/syncs", "apps:read:list_syncs"},
		{"GetAppSync", "get-app-sync", "get_app_sync", "/apps/{app_id}/syncs/{sync_id}", "apps:read:get_sync"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			endpoint := byMethod[tc.method]
			require.Equal(t, tc.command, endpoint.CommandName)
			require.Equal(t, tc.tool, endpoint.ToolName)
			require.Equal(t, http.MethodGet, endpoint.HTTPMethod)
			require.Equal(t, tc.path, endpoint.Path)
			require.Equal(t, tc.permission, endpoint.AuthzPermission)
		})
	}
}

func TestUpdateWebhookCatalog(t *testing.T) {
	byMethod := map[string]Endpoint{}
	for _, endpoint := range Discover() {
		byMethod[endpoint.MethodName] = endpoint
	}
	endpoint := byMethod["UpdateWebhook"]
	require.Equal(t, "webhooks:write:update", endpoint.AuthzPermission)
	require.Equal(t, "update-webhook", endpoint.CommandName)
	require.Equal(t, "update_webhook", endpoint.ToolName)
	require.Equal(t, http.MethodPost, endpoint.HTTPMethod)
	require.Equal(t, "/webhooks/{id}", endpoint.Path)
	require.Equal(t, "*", endpoint.Body)
	require.Equal(t, []string{"id"}, endpoint.PathParams)
}

func TestListFunctionsCatalog(t *testing.T) {
	byMethod := map[string]Endpoint{}
	for _, endpoint := range Discover() {
		byMethod[endpoint.MethodName] = endpoint
	}

	list := byMethod["ListFunctions"]
	require.Equal(t, "list-functions", list.CommandName)
	require.True(t, list.CommandNameExplicit)
	require.Equal(t, "list_env_functions", list.ToolName)
	require.Equal(t, http.MethodGet, list.HTTPMethod)
	require.Equal(t, "/functions", list.Path)
	require.Equal(t, "functions:read:list", list.AuthzPermission)
	require.Empty(t, list.PathParams)
	require.NotNil(t, list.Input.Fields().ByName("metadata_type"))

	// the per-app endpoint keeps its command and tool name
	require.Equal(t, "get-functions", byMethod["GetFunctions"].CommandName)
	require.Equal(t, "list_functions", byMethod["GetFunctions"].ToolName)

	require.NotEqual(t, byMethod["GetFunctions"].CommandName, list.CommandName)

	tools := map[string]string{}
	for _, endpoint := range Discover() {
		if other, ok := tools[endpoint.ToolName]; ok && other != endpoint.MethodName {
			t.Errorf("tool %q is used by %s and %s", endpoint.ToolName, other, endpoint.MethodName)
		}
		tools[endpoint.ToolName] = endpoint.MethodName
	}
}
