package apiv2oauth

import (
	"testing"

	"github.com/inngest/inngest/pkg/api/v2/apiv2endpoint"
	"github.com/stretchr/testify/require"
)

func TestScopesForEndpoints(t *testing.T) {
	endpoints := []apiv2endpoint.Endpoint{
		{AuthzPermission: "accounts:read:get"},
		{AuthzPermission: "accounts:read:usage"},
		{AuthzPermission: "apps:read:get"},
		{AuthzPermission: "apps:read:list"},
		{AuthzPermission: "functions:write:invoke"},
		{AuthzPermission: "webhooks:write:create"},
		{AuthzPermission: "webhooks:write:update"},
		{AuthzPermission: "event_keys:read:list"},
		{AuthzPermission: "api_keys:write:create"},
		{AuthzPermission: "partners:read:list_accounts"},
		{AuthzPermission: ""},
	}

	require.Equal(t, []string{
		"accounts:read:*",
		"apps:read:*",
		"functions:write:*",
		"webhooks:write:*",
	}, scopesForEndpoints(endpoints, cliExcludedResources))
}

func TestCLIScopesExcludeNonDelegatableKeys(t *testing.T) {
	scopes := CLIScopes()
	require.Contains(t, scopes, "accounts:read:*")
	require.Contains(t, scopes, "events:read:*")
	require.Contains(t, scopes, "functions:read:*")

	require.Contains(t, scopes, "apps:read:*")
	require.Contains(t, scopes, "apps:write:*")
	require.Contains(t, scopes, "webhooks:write:*")
	require.NotContains(t, scopes, "event_keys:read:*")
	require.NotContains(t, scopes, "signing_keys:read:*")
}

func TestFunctionArchiveScopes(t *testing.T) {
	for _, method := range []string{"ArchiveFunction", "UnarchiveFunction"} {
		t.Run(method, func(t *testing.T) {
			var endpoints []apiv2endpoint.Endpoint
			for _, endpoint := range apiv2endpoint.Discover() {
				if endpoint.MethodName == method {
					endpoints = append(endpoints, endpoint)
				}
			}
			require.Len(t, endpoints, 1)
			require.Equal(t, []string{"functions:write:*"}, scopesForEndpoints(endpoints, cliExcludedResources))
			require.Contains(t, CLIScopes(), "functions:write:*")
		})
	}
}

func TestListFunctionsScope(t *testing.T) {
	var endpoints []apiv2endpoint.Endpoint
	for _, endpoint := range apiv2endpoint.Discover() {
		if endpoint.MethodName == "ListFunctions" {
			endpoints = append(endpoints, endpoint)
		}
	}
	require.Len(t, endpoints, 1)
	require.Equal(t, []string{"functions:read:*"}, scopesForEndpoints(endpoints, cliExcludedResources))
}
