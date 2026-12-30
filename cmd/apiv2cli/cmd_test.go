package apiv2cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	cliauth "github.com/inngest/inngest/cmd/internal/auth"
	"github.com/inngest/inngest/pkg/api/v2/apiv2endpoint"
	"github.com/inngest/inngest/pkg/inngest/version"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCommandLoginGuidance(t *testing.T) {
	for _, test := range []struct {
		name      string
		args      []string
		status    int
		wantLogin bool
	}{
		{"cloud without credentials", []string{"--prod"}, 401, true},
		{"explicit cloud host", []string{"--api-host", "https://api.inngest.com"}, 401, true},
		{"API key rejected", []string{"--prod", "--api-key", "test-key"}, 401, false},
		{"signing key rejected", []string{"--prod", "--signing-key", "test-key"}, 401, false},
		{"forbidden", []string{"--prod"}, 403, false},
		{"server error", []string{"--prod"}, 500, false},
		{"local server", nil, 401, true},
		{"custom server", []string{"--api-host", "https://example.com"}, 401, true},
		{"public endpoint", []string{"--prod"}, 200, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("INNGEST_CONFIG_DIR", t.TempDir())
			t.Setenv("INNGEST_API_KEY", "")
			t.Setenv("INNGEST_SIGNING_KEY", "")
			const body = `{"errors":[{"code":"authorization_header_missing","message":"authorization header missing or invalid"}]}`
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: test.status,
					Status:     fmt.Sprintf("%d %s", test.status, http.StatusText(test.status)),
					Body:       io.NopCloser(strings.NewReader(body)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			})
			cmd := Command()
			cmd.Writer = &bytes.Buffer{}
			err := cmd.Run(context.Background(), append([]string{"api", "get-apps"}, test.args...))
			if test.status == http.StatusOK {
				require.NoError(t, err)
			} else if test.wantLogin {
				require.ErrorContains(t, err, "Authentication required. Log into Inngest Cloud with:")
				lines := strings.Split(err.Error(), "\n")
				require.Contains(t, lines, "inngest login")
				require.Contains(t, lines, "npx inngest-cli@latest login")
				require.ErrorContains(t, err, "or provide an API key")
				require.True(t, strings.HasSuffix(err.Error(), "or provide an API key\n"))
			} else {
				require.EqualError(t, err, fmt.Sprintf("%d %s: %s", test.status, http.StatusText(test.status), body))
			}
		})
	}
}

func TestAPIRedirectCredentialSafety(t *testing.T) {
	for _, test := range []struct {
		name, target string
		auth         bool
		hops         int
		wantError    bool
	}{
		{"https", "https://api.inngest.com/v2/apps", true, 1, false},
		{"http downgrade", "http://api.inngest.com/v2/apps", true, 1, true},
		{"loopback", "http://127.0.0.1:8090/v2/apps", true, 1, false},
		{"no credentials", "http://example.com/v2/apps", false, 1, false},
		{"redirect limit", "https://api.inngest.com/v2/apps", true, 10, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, test.target, nil)
			if test.auth {
				req.Header.Set("Authorization", "Bearer test-token")
			}
			err := checkAPIRedirect(req, make([]*http.Request, test.hops))
			if test.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestDiscoverEndpointsFromProto(t *testing.T) {
	endpoints := discoverEndpoints()
	require.NotEmpty(t, endpoints)

	byName := map[string]endpoint{}
	for _, ep := range endpoints {
		byName[ep.name] = ep
	}

	require.NotContains(t, byName, "-schema-only")
	require.NotContains(t, byName, "create-partner-account")
	require.NotContains(t, byName, "fetch-partner-accounts")
	require.NotContains(t, byName, "fetch-account")
	require.NotContains(t, byName, "list-webhooks")
	require.Contains(t, byName, "get-account")
	require.Contains(t, byName, "get-webhooks")
	require.Equal(t, http.MethodPost, byName["invoke-function"].method)
	require.Equal(t, "/apps/{app_id}/functions/{function_id}/invoke", byName["invoke-function"].path)
	require.Equal(t, []string{"app_id", "function_id"}, byName["invoke-function"].pathParams)
	require.Equal(t, http.MethodGet, byName["get-function-trace"].method)
	require.Equal(t, "/runs/{run_id}/trace", byName["get-function-trace"].path)
	require.NotContains(t, byName, "get-runs")
	require.Equal(t, "/runs", byName["get-function-runs"].path)
	require.Empty(t, byName["get-function-runs"].pathParams)
	require.Equal(t, http.MethodPost, byName["send-event"].method)
	require.Equal(t, "/events", byName["send-event"].path)
}

func TestCanonicalCommandEndpointsPrefersExplicitNameOwner(t *testing.T) {
	endpoints := canonicalCommandEndpoints([]apiv2endpoint.Endpoint{
		{MethodName: "Derived", CommandName: "get-runs"},
		{MethodName: "Explicit", CommandName: "get-runs", CommandNameExplicit: true},
		{MethodName: "Other", CommandName: "get-app"},
	})

	methods := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		methods = append(methods, endpoint.MethodName)
	}
	require.ElementsMatch(t, []string{"Explicit", "Other"}, methods)
}

func TestEndpointCommandNameNormalizesReadVerbs(t *testing.T) {
	require.Equal(t, "get-account", endpointCommandName("FetchAccount"))
	require.Equal(t, "get-webhooks", endpointCommandName("ListWebhooks"))
	require.Equal(t, "get-function-run", endpointCommandName("GetFunctionRun"))
	require.Equal(t, "get-function-runs", endpointCommandName("ListRuns"))
	require.Equal(t, "create-env", endpointCommandName("CreateEnv"))
}

func TestCommandHelpUsesTopLevelAPIAndBetaLabel(t *testing.T) {
	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"--help",
	})

	require.NoError(t, err)
	require.Contains(t, out.String(), "inngest api [target/auth flags] <endpoint> [endpoint flags]")
	require.Contains(t, out.String(), "Call Inngest REST API v2 endpoints (beta)")
	require.Contains(t, out.String(), "Beta: this command is under active development and may change.")
	require.Contains(t, out.String(), "Authentication: https://api-docs.inngest.com/authentication")
	require.NotContains(t, out.String(), "inngest alpha api [target/auth flags]")
}

func TestMovedCommandTellsUsersToUseTopLevelAPI(t *testing.T) {
	cmd := MovedCommand()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
	})

	require.NoError(t, err)
	require.Contains(t, out.String(), "The alpha api command has moved. Use `inngest api` instead.")
}

func TestEndpointCommandsIncludeOperationAndInheritedFlagHelp(t *testing.T) {
	var invoke *cli.Command
	for _, cmd := range endpointCommands() {
		if cmd.Name == "invoke-function" {
			invoke = cmd
			break
		}
	}

	require.NotNil(t, invoke)
	require.Equal(t, "Invoke function", invoke.Usage)
	require.Contains(t, invoke.Description, "Endpoint: POST /apps/{app_id}/functions/{function_id}/invoke")
	require.Contains(t, invoke.Description, "--prod")
	require.Contains(t, invoke.Description, "INNGEST_API_KEY")
	require.Contains(t, invoke.Description, "INNGEST_ENV")
	require.Contains(t, invoke.Description, "/v2")
	require.Contains(t, invoke.Description, "Authentication: https://api-docs.inngest.com/authentication")
	require.NotContains(t, invoke.Description, "inngest alpha api")
}

func TestCommandTelemetryContextIncludesEndpointAndFlagNamesOnly(t *testing.T) {
	var getEventRuns endpoint
	for _, ep := range discoverEndpoints() {
		if ep.name == "get-event-runs" {
			getEventRuns = ep
			break
		}
	}
	require.NotEmpty(t, getEventRuns.name)

	var endpointCommand *cli.Command
	for _, command := range endpointCommands() {
		if command.Name == getEventRuns.name {
			endpointCommand = command
			break
		}
	}
	require.NotNil(t, endpointCommand)

	app := Command()
	endpointCommand.Action = func(_ context.Context, cmd *cli.Command) error {
		require.Equal(t, map[string]any{
			"endpoint": "get-event-runs",
			"flags":    []string{"include-output", "limit", "prod"},
		}, commandTelemetryContext(cmd, getEventRuns))
		return nil
	}
	app.Commands = []*cli.Command{endpointCommand}

	err := app.Run(context.Background(), []string{
		"api",
		"--prod",
		"get-event-runs",
		"01KTCTWSZJEKAFEDA4F9GYHFQW",
		"--include-output",
		"--limit", "5",
	})

	require.NoError(t, err)
}

func TestEndpointFlagsUseProtoFieldDescriptions(t *testing.T) {
	var invoke endpoint
	for _, ep := range discoverEndpoints() {
		if ep.name == "invoke-function" {
			invoke = ep
			break
		}
	}
	require.NotEmpty(t, invoke.name)

	flags := endpointFlags(invoke)
	byName := map[string]cli.Flag{}
	for _, flag := range flags {
		byName[flag.Names()[0]] = flag
	}

	require.Contains(t, byName["data"].String(), "JSON object containing the input data for the function")
	require.Contains(t, byName["function-id"].String(), "The ID of the function to invoke")
	require.Contains(t, byName["idempotency-key"].String(), "Optional idempotency key")
}

func TestEventReadHelp(t *testing.T) {
	for _, name := range []string{"list-events", "get-event"} {
		t.Run(name, func(t *testing.T) {
			cmd := Command()
			var out bytes.Buffer
			cmd.Writer = &out
			require.NoError(t, cmd.Run(t.Context(), []string{"api", name, "--help"}))
			require.Contains(t, out.String(), "Payloads can contain personal data and be large, so request them only when needed.")
			require.Contains(t, out.String(), "Default CLI and MCP OAuth scopes include events:read:*, so agents can read payloads.")
			require.Contains(t, out.String(), "Events can be up to 5 MiB in Cloud (less on lower plans).")
			if name == "list-events" {
				require.Contains(t, out.String(), "With include=payload the maximum and default are 5")
				require.Contains(t, out.String(), "up to 20 names, with up to 256 characters each and no backslashes or control characters")
				require.Contains(t, out.String(), "ID of the last returned event from the previous response.")
				require.Contains(t, out.String(), "Defaults to one hour before until, or one hour before the current time if until is omitted.")
			} else {
				require.Contains(t, out.String(), "Internal inngest/ events are not returned.")
			}
		})
	}
}

func TestDeprecatedEndpointFlagsAreHidden(t *testing.T) {
	var trace endpoint
	for _, ep := range discoverEndpoints() {
		if ep.name == "get-function-trace" {
			trace = ep
			break
		}
	}
	require.NotEmpty(t, trace.name)

	flags := endpointFlags(trace)
	byName := map[string]cli.Flag{}
	for _, flag := range flags {
		byName[flag.Names()[0]] = flag
	}

	legacy, ok := byName["include-output"].(*cli.BoolFlag)
	require.True(t, ok)
	require.True(t, legacy.Hidden)
	canonical, ok := byName["include"].(*cli.StringSliceFlag)
	require.True(t, ok)
	require.False(t, canonical.Hidden)
}

func TestRerunFromStepFlagsDescribeSimpleShape(t *testing.T) {
	var rerun endpoint
	for _, ep := range discoverEndpoints() {
		if ep.name == "rerun" {
			rerun = ep
			break
		}
	}
	require.NotEmpty(t, rerun.name)

	flags := endpointFlags(rerun)
	byName := map[string]cli.Flag{}
	for _, flag := range flags {
		byName[flag.Names()[0]] = flag
	}

	require.Contains(t, byName["from-step"].String(), "Step name to rerun from")
	require.Contains(t, byName["input"].String(), "replacement step input as a JSON array")
}

func TestEndpointDescriptionReferencesValidFlags(t *testing.T) {
	var invoke endpoint
	for _, ep := range discoverEndpoints() {
		if ep.name == "invoke-function" {
			invoke = ep
			break
		}
	}
	require.NotEmpty(t, invoke.name)

	valid := map[string]bool{}
	for _, flag := range commonFlags() {
		for _, name := range flag.Names() {
			valid["--"+name] = true
		}
	}

	desc := endpointDescription(invoke)
	for _, match := range regexp.MustCompile(`--[a-z][a-z0-9-]*`).FindAllString(desc, -1) {
		require.True(t, valid[match],
			"endpointDescription references %s, which is not defined in commonFlags(); keep the inherited-flag block in sync", match)
	}
}

func TestCommandCallsGeneratedEndpoint(t *testing.T) {
	previousVersion := version.Version
	previousHash := version.Hash
	version.Version = "v1.2.3-rc1"
	version.Hash = "a1b2c3d"
	t.Cleanup(func() {
		version.Version = previousVersion
		version.Hash = previousHash
	})

	var gotPath string
	var gotAuth string
	var gotEnv string
	var gotContentType string
	var gotUserAgent string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotEnv = r.Header.Get("X-Inngest-Env")
		gotContentType = r.Header.Get("Content-Type")
		gotUserAgent = r.UserAgent()
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"runId":"01J00000000000000000000000"}}`))
	}))
	defer srv.Close()

	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"invoke-function",
		"--api-host", srv.URL,
		"--signing-key", "signkey-test-abc",
		"--env", "branch-a",
		"--app-id", "my app",
		"--function-id", "hello/world",
		"--data", `{"message":"hi"}`,
		"--idempotency-key", "idem-1",
	})

	require.NoError(t, err)
	require.Equal(t, "/api/v2/apps/my%20app/functions/hello%2Fworld/invoke", gotPath)
	require.Equal(t, "Bearer signkey-test-abc", gotAuth)
	require.Equal(t, "branch-a", gotEnv)
	require.Equal(t, "application/json", gotContentType)
	require.Equal(t, "inngest-cli/v1.2.3-rc1", gotUserAgent)
	require.Equal(t, map[string]any{
		"data":           map[string]any{"message": "hi"},
		"idempotencyKey": "idem-1",
	}, gotBody)
	require.Contains(t, out.String(), `"runId": "01J00000000000000000000000"`)
}

func TestCommandFunctionStateActions(t *testing.T) {
	for _, action := range []struct{ name, response string }{
		{"pause", `{"data":{"id":"fn","isPaused":true}}`},
		{"resume", `{"data":{"id":"fn","isPaused":false}}`},
		{"archive", `{"data":{"id":"fn","isArchived":true}}`},
		{"unarchive", `{"data":{"id":"fn","isArchived":false}}`},
	} {
		t.Run(action.name, func(t *testing.T) {
			var method, path, body, env string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path, env = r.Method, r.URL.Path, r.Header.Get("X-Inngest-Env")
				data, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				body = string(data)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(action.response))
			}))
			defer srv.Close()
			cmd := Command()
			var out bytes.Buffer
			cmd.Writer = &out
			err := cmd.Run(t.Context(), []string{"api", action.name + "-function", "--api-host", srv.URL, "--env", "branch-a", "--app-id", "app", "--function-id", "fn"})
			require.NoError(t, err)
			require.Equal(t, http.MethodPost, method)
			require.Equal(t, "/api/v2/apps/app/functions/fn/"+action.name, path)
			require.Empty(t, body)
			require.Equal(t, "branch-a", env)
			require.JSONEq(t, action.response, out.String())
		})
	}
}

func TestWriteSandboxFileSendsRawBodyAndQueryParameters(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "upload.txt")
	require.NoError(t, os.WriteFile(filePath, []byte("sandbox file"), 0o600))

	var gotBody []byte
	var gotQuery url.Values
	var gotContentType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		gotBody, err = io.ReadAll(r.Body)
		require.NoError(t, err)
		gotQuery = r.URL.Query()
		gotContentType = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"path":"/tmp/upload.txt","bytesWritten":"12"}}`))
	}))
	defer server.Close()

	cmd := Command()
	cmd.Writer = &bytes.Buffer{}
	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", server.URL,
		"write-sandbox-file",
		"sandbox-id",
		"--path", "/tmp/upload.txt",
		"--mode", "0640",
		"--body-file", filePath,
	})

	require.NoError(t, err)
	require.Equal(t, []byte("sandbox file"), gotBody)
	require.Equal(t, "/tmp/upload.txt", gotQuery.Get("path"))
	require.Equal(t, "0640", gotQuery.Get("mode"))
	require.Equal(t, "application/octet-stream", gotContentType)
}

func TestReadSandboxFileStreamsRawResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/tmp/download.txt", r.URL.Query().Get("path"))
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte{'a', 0, 'b'})
	}))
	defer server.Close()

	cmd := Command()
	output := &bytes.Buffer{}
	cmd.Writer = output
	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", server.URL,
		"read-sandbox-file",
		"sandbox-id",
		"--path", "/tmp/download.txt",
	})

	require.NoError(t, err)
	require.Equal(t, []byte{'a', 0, 'b'}, output.Bytes())
}

func TestWriteSandboxFileFlagsDoNotConflict(t *testing.T) {
	var writeFile endpoint
	for _, ep := range discoverEndpoints() {
		if ep.name == "write-sandbox-file" {
			writeFile = ep
			break
		}
	}
	require.NotEmpty(t, writeFile.name)

	counts := map[string]int{}
	for _, flag := range endpointFlags(writeFile) {
		counts[flag.Names()[0]]++
	}
	require.Equal(t, 1, counts["body"])
	require.Equal(t, 1, counts["body-file"])
	require.Equal(t, 1, counts["path"])
	require.Equal(t, 1, counts["mode"])
}

func TestCommandSendsEvent(t *testing.T) {
	var gotBody map[string]any
	var gotEnv string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/api/v2/events", r.URL.Path)
		gotEnv = r.Header.Get("X-Inngest-Env")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"eventId":"01K1QQ3VQ8R3M8QX4D51J8G7XH"}}`))
	}))
	defer srv.Close()

	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", srv.URL,
		"--env", "branch-a",
		"send-event",
		"--name", "app/user.created",
		"--data", `{"userId":"user-1"}`,
		"--user", `{"id":"user-1"}`,
		"--id", "event-1",
		"--ts", "1786032000000",
	})

	require.NoError(t, err)
	require.Equal(t, "branch-a", gotEnv)
	require.Equal(t, map[string]any{
		"name": "app/user.created",
		"data": map[string]any{"userId": "user-1"},
		"user": map[string]any{"id": "user-1"},
		"id":   "event-1",
		"ts":   float64(1786032000000),
	}, gotBody)
	require.Contains(t, out.String(), `"eventId": "01K1QQ3VQ8R3M8QX4D51J8G7XH"`)
}

func TestCommandBuildsReplayBody(t *testing.T) {
	var gotMethod, gotPath, gotQuery string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.RawQuery
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"data":{"id":"550e8400-e29b-41d4-a716-446655440000","createdAt":"2026-01-03T00:00:00Z"}}`))
	}))
	defer srv.Close()

	var out bytes.Buffer
	cmd := Command()
	cmd.Writer = &out
	err := cmd.Run(t.Context(), []string{
		"api", "--api-host", srv.URL, "create-replay",
		"--app-id", "my-app",
		"--name", "Replay orders",
		"--function-id", "orders-created",
		"--statuses", "FAILED", "--statuses", "CANCELLED",
		"--from", "2026-01-01T00:00:00.123Z",
		"--until", "2026-01-02T00:00:00Z",
	})
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, gotMethod)
	require.Equal(t, "/api/v2/apps/my-app/functions/orders-created/replays", gotPath)
	require.Empty(t, gotQuery)
	require.Equal(t, map[string]any{
		"name":     "Replay orders",
		"statuses": []any{"FAILED", "CANCELLED"},
		"from":     "2026-01-01T00:00:00.123Z", "until": "2026-01-02T00:00:00Z",
	}, gotBody)
	require.Contains(t, out.String(), `"id": "550e8400-e29b-41d4-a716-446655440000"`)
}

func TestCommandReplayRequiresFields(t *testing.T) {
	fields := []struct {
		flag, jsonName, value string
	}{
		{"app-id", "appId", "my-app"},
		{"name", "name", "Replay orders"},
		{"function-id", "functionId", "orders-created"},
		{"from", "from", "2026-01-01T00:00:00Z"},
		{"until", "until", "2026-01-02T00:00:00Z"},
		{"statuses", "statuses", "FAILED"},
	}
	for _, missing := range fields {
		for _, input := range []string{"flags", "body"} {
			t.Run(missing.flag+"/"+input, func(t *testing.T) {
				args := []string{"api", "--api-host", "http://localhost:1", "create-replay"}
				body := map[string]any{}
				for _, field := range fields {
					if field.flag == missing.flag {
						continue
					}
					if input == "flags" || field.flag == "app-id" || field.flag == "function-id" {
						args = append(args, "--"+field.flag, field.value)
					}
					body[field.jsonName] = field.value
					if field.jsonName == "statuses" {
						body[field.jsonName] = []string{field.value}
					}
				}
				if input == "body" {
					encoded, err := json.Marshal(body)
					require.NoError(t, err)
					args = append(args, "--body", string(encoded))
				}
				cmd := Command()
				cmd.Writer = &bytes.Buffer{}
				err := cmd.Run(t.Context(), args)
				if missing.flag == "app-id" || missing.flag == "function-id" {
					require.EqualError(t, err, fmt.Sprintf("missing required --%s or positional argument <%s>", missing.flag, missing.flag))
				} else {
					require.EqualError(t, err, fmt.Sprintf("missing required --%s or body field %q", missing.flag, missing.jsonName))
				}
			})
		}
	}
}

func TestCommandBuildsRerunFromStepBody(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"runId":"01J00000000000000000000000"}}`))
	}))
	defer srv.Close()

	cmd := Command()
	cmd.Writer = &bytes.Buffer{}
	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", srv.URL,
		"rerun",
		"01J00000000000000000000001",
		"--from-step", "step 2",
		"--input", `[{"foo":"bar"}]`,
	})

	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"fromStep": map[string]any{
			"stepId": "step 2",
			"input":  []any{map[string]any{"foo": "bar"}},
		},
	}, gotBody)

	cmd = Command()
	cmd.Writer = &bytes.Buffer{}
	err = cmd.Run(context.Background(), []string{
		"api",
		"--api-host", srv.URL,
		"rerun",
		"01J00000000000000000000001",
		"--body", `{"fromStep":{"stepId":"step 3","input":[1]}}`,
	})

	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"fromStep": map[string]any{
			"stepId": "step 3",
			"input":  []any{float64(1)},
		},
	}, gotBody)
}

func TestCommandUsesQueryParamsForGetEndpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		args  []string
		query string
	}{
		"include selector":     {args: []string{"--include", "output"}, query: "include=output"},
		"legacy includeOutput": {args: []string{"--include-output"}, query: "includeOutput=true"},
	} {
		t.Run(name, func(t *testing.T) {
			var gotQuery string

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotQuery = r.URL.RawQuery
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{},"metadata":{}}`))
			}))
			defer srv.Close()

			cmd := Command()
			out := bytes.Buffer{}
			cmd.Writer = &out

			args := []string{
				"api",
				"--api-host", srv.URL,
				"get-function-trace",
				"--run-id", "01J00000000000000000000000",
			}
			err := cmd.Run(context.Background(), append(args, tc.args...))

			require.NoError(t, err)
			require.Equal(t, tc.query, gotQuery)
		})
	}
}

func TestCommandAcceptsRFC3339TimestampQueryFlags(t *testing.T) {
	var gotQuery url.Values

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[],"metadata":{},"page":{}}`))
	}))
	defer srv.Close()

	cmd := Command()
	cmd.Writer = &bytes.Buffer{}

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", srv.URL,
		"get-function-runs",
		"--status", "FAILED",
		"--from", "2026-07-20T00:00:00-04:00",
		"--until", "2026-07-20T23:59:59.999999999-04:00",
		"--time-field", "queuedAt",
		"--order", "DESC",
		"--limit", "20",
		"--include", "output",
	})

	require.NoError(t, err)
	require.Equal(t, []string{"FAILED"}, gotQuery["status"])
	require.Equal(t, "2026-07-20T00:00:00-04:00", gotQuery.Get("from"))
	require.Equal(t, "2026-07-20T23:59:59.999999999-04:00", gotQuery.Get("until"))
	require.Equal(t, "queuedAt", gotQuery.Get("timeField"))
	require.Equal(t, "DESC", gotQuery.Get("order"))
	require.Equal(t, "20", gotQuery.Get("limit"))
	require.Equal(t, []string{"output"}, gotQuery["include"])
}

func TestParseTimestamp(t *testing.T) {
	t.Run("plain RFC 3339", func(t *testing.T) {
		value, err := parseTimestamp("2026-07-20T00:00:00-04:00")

		require.NoError(t, err)
		require.Equal(t, "2026-07-20T00:00:00-04:00", value)
	})

	t.Run("JSON string", func(t *testing.T) {
		value, err := parseTimestamp(`"2026-07-20T00:00:00-04:00"`)

		require.NoError(t, err)
		require.Equal(t, "2026-07-20T00:00:00-04:00", value)
	})

	t.Run("invalid", func(t *testing.T) {
		_, err := parseTimestamp("yesterday")

		require.Error(t, err)
	})
}

func TestCommandAcceptsPositionalPathParams(t *testing.T) {
	var gotPath string
	var gotQuery string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{},"metadata":{}}`))
	}))
	defer srv.Close()

	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", srv.URL,
		"get-function-trace",
		"01J00000000000000000000000",
		"--include-output",
	})

	require.NoError(t, err)
	require.Equal(t, "/api/v2/runs/01J00000000000000000000000/trace", gotPath)
	require.Equal(t, "includeOutput=true", gotQuery)
}

func TestCommandAcceptsMultiplePositionalPathParams(t *testing.T) {
	var gotPath string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"runId":"01J00000000000000000000000"}}`))
	}))
	defer srv.Close()

	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", srv.URL,
		"invoke-function",
		"my app",
		"hello/world",
		"--data", `{"message":"hi"}`,
	})

	require.NoError(t, err)
	require.Equal(t, "/api/v2/apps/my%20app/functions/hello%2Fworld/invoke", gotPath)
	require.Equal(t, map[string]any{
		"data": map[string]any{"message": "hi"},
	}, gotBody)
}

func TestCommandFlagOverridesPositionalPathParam(t *testing.T) {
	var gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{},"metadata":{}}`))
	}))
	defer srv.Close()

	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", srv.URL,
		"get-function-trace",
		"positional-id",
		"--run-id", "flag-id",
	})

	require.NoError(t, err)
	require.Equal(t, "/api/v2/runs/flag-id/trace", gotPath)
}

func TestCommandMissingPathParamReportsBothInputs(t *testing.T) {
	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", "http://localhost:1",
		"get-function-trace",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "missing required --run-id or positional argument <run-id>")
}

func TestCommandRejectsExtraPositionalArgs(t *testing.T) {
	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", "http://localhost:1",
		"get-function-trace",
		"01J00000000000000000000000",
		"extra-junk",
	})

	require.Error(t, err)
	require.Contains(t, err.Error(), "unexpected positional argument(s): extra-junk")
}

func TestCommandUsesAPIPortForAPIHost(t *testing.T) {
	var gotPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{},"metadata":{}}`))
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(srvURL.Host)
	require.NoError(t, err)
	apiPort, err := strconv.Atoi(port)
	require.NoError(t, err)

	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err = cmd.Run(context.Background(), []string{
		"api",
		"--api-host", "127.0.0.1",
		"--api-port", strconv.Itoa(apiPort),
		"health",
	})

	require.NoError(t, err)
	require.Equal(t, "/api/v2/health", gotPath)
}

func TestResolveBaseURLProdUsesCloud(t *testing.T) {
	var baseURL string
	cmd := Command()
	cmd.Commands = []*cli.Command{
		{
			Name: "capture",
			Action: func(ctx context.Context, cmd *cli.Command) error {
				var err error
				baseURL, err = resolveBaseURL(ctx, cmd)
				return err
			},
		},
	}

	err := cmd.Run(context.Background(), []string{
		"api",
		"--prod",
		"capture",
	})

	require.NoError(t, err)
	require.Equal(t, cloudAPIURL, baseURL)
}

func TestResolveBaseURLCustomTargetOverridesProd(t *testing.T) {
	var baseURL string
	cmd := Command()
	cmd.Commands = []*cli.Command{
		{
			Name: "capture",
			Action: func(ctx context.Context, cmd *cli.Command) error {
				var err error
				baseURL, err = resolveBaseURL(ctx, cmd)
				return err
			},
		},
	}

	err := cmd.Run(context.Background(), []string{
		"api",
		"--prod",
		"--api-host", "http://localhost:1",
		"capture",
	})

	require.NoError(t, err)
	require.Equal(t, "http://localhost:1/api/v2", baseURL)
}

func TestResolveBaseURLAppliesAPIPortToURLHostWithoutPort(t *testing.T) {
	var baseURL string
	cmd := Command()
	cmd.Commands = []*cli.Command{
		{
			Name: "capture",
			Action: func(ctx context.Context, cmd *cli.Command) error {
				var err error
				baseURL, err = resolveBaseURL(ctx, cmd)
				return err
			},
		},
	}

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", "http://127.0.0.1",
		"--api-port", "8090",
		"capture",
	})

	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:8090/api/v2", baseURL)
}

func TestResolveBaseURLDoesNotApplyDefaultPortToURLHost(t *testing.T) {
	var baseURL string
	cmd := Command()
	cmd.Commands = []*cli.Command{
		{
			Name: "capture",
			Action: func(ctx context.Context, cmd *cli.Command) error {
				var err error
				baseURL, err = resolveBaseURL(ctx, cmd)
				return err
			},
		},
	}

	err := cmd.Run(context.Background(), []string{
		"api",
		"--api-host", "https://inngest.example.com",
		"capture",
	})

	require.NoError(t, err)
	require.Equal(t, "https://inngest.example.com/api/v2", baseURL)
}

func TestResolveBaseURLAPIPortOverridesProd(t *testing.T) {
	var baseURL string
	cmd := Command()
	cmd.Commands = []*cli.Command{
		{
			Name: "capture",
			Action: func(ctx context.Context, cmd *cli.Command) error {
				var err error
				baseURL, err = resolveBaseURL(ctx, cmd)
				return err
			},
		},
	}

	err := cmd.Run(context.Background(), []string{
		"api",
		"--prod",
		"--api-port", "9999",
		"capture",
	})

	require.NoError(t, err)
	require.Equal(t, "http://localhost:9999/api/v2", baseURL)
}

func TestResolveBaseURLDefaultsToDevServer(t *testing.T) {
	t.Setenv("INNGEST_API_HOST", "")
	t.Setenv("INNGEST_API_PORT", "")
	t.Setenv("INNGEST_PROD", "")

	var baseURL string
	cmd := Command()
	cmd.Commands = []*cli.Command{
		{
			Name: "capture",
			Action: func(ctx context.Context, cmd *cli.Command) error {
				var err error
				baseURL, err = resolveBaseURL(ctx, cmd)
				return err
			},
		},
	}

	err := cmd.Run(context.Background(), []string{
		"api",
		"capture",
	})

	require.NoError(t, err)
	require.Equal(t, defaultDevServerURL, baseURL)
}

func TestCommandPrefersAPIKeyOverSigningKeyEnv(t *testing.T) {
	t.Setenv("INNGEST_API_KEY", "sk-inn-api-test")
	t.Setenv("INNGEST_SIGNING_KEY", "signkey-test")

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{},"metadata":{}}`))
	}))
	defer srv.Close()

	cmd := Command()
	out := bytes.Buffer{}
	cmd.Writer = &out

	err := cmd.Run(context.Background(), []string{
		"api",
		"health",
		"--api-host", srv.URL,
	})

	require.NoError(t, err)
	require.Equal(t, "Bearer sk-inn-api-test", gotAuth)
}

func TestCommandUsesStoredOAuthForMatchingResource(t *testing.T) {
	t.Setenv("INNGEST_API_KEY", "")
	t.Setenv("INNGEST_SIGNING_KEY", "signkey-legacy")
	t.Setenv("INNGEST_CONFIG_DIR", t.TempDir())

	var gotAuth string
	var gotEnv string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotEnv = r.Header.Get("X-Inngest-Env")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{},"metadata":{}}`))
	}))
	defer server.Close()

	store, err := cliauth.NewStore()
	require.NoError(t, err)
	require.NoError(t, store.Save(cliauth.Metadata{
		Issuer:               server.URL,
		Resource:             server.URL + "/v2",
		ClientID:             cliauth.ClientID,
		SessionID:            "session-id",
		SessionExpiresAt:     time.Now().Add(time.Hour),
		AccountID:            "account-id",
		ResourceBoundaryMode: "all_envs",
	}, cliauth.Credential{
		AccessToken:  "inngest_at_stored",
		RefreshToken: "inngest_rt_stored",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}, true))

	cmd := Command()
	cmd.Writer = &bytes.Buffer{}
	err = cmd.Run(context.Background(), []string{
		"api",
		"health",
		"--api-host", server.URL,
	})

	require.NoError(t, err)
	require.Equal(t, "Bearer inngest_at_stored", gotAuth)
	require.Empty(t, gotEnv)
}

func TestCommandIgnoresStoredOAuthForDifferentResource(t *testing.T) {
	t.Setenv("INNGEST_API_KEY", "")
	t.Setenv("INNGEST_SIGNING_KEY", "")
	t.Setenv("INNGEST_CONFIG_DIR", t.TempDir())

	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{},"metadata":{}}`))
	}))
	defer server.Close()

	store, err := cliauth.NewStore()
	require.NoError(t, err)
	require.NoError(t, store.Save(cliauth.Metadata{
		Issuer:           "https://api.inngest.com",
		Resource:         "https://api.inngest.com/v2",
		ClientID:         cliauth.ClientID,
		SessionID:        "session-id",
		SessionExpiresAt: time.Now().Add(time.Hour),
		AccountID:        "account-id",
	}, cliauth.Credential{
		AccessToken:  "inngest_at_stored",
		RefreshToken: "inngest_rt_stored",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}, true))

	cmd := Command()
	cmd.Writer = &bytes.Buffer{}
	err = cmd.Run(context.Background(), []string{
		"api",
		"health",
		"--api-host", server.URL,
	})

	require.NoError(t, err)
	require.Empty(t, gotAuth)
}

func TestNormalizeAPIURL(t *testing.T) {
	tests := []struct {
		name     string
		rawURL   string
		expected string
	}{
		{
			name:     "official cloud origin uses hosted v2 path",
			rawURL:   "https://api.inngest.com",
			expected: "https://api.inngest.com/v2",
		},
		{
			name:     "self hosted origin uses oss api v2 path",
			rawURL:   "https://inngest.example.com",
			expected: "https://inngest.example.com/api/v2",
		},
		{
			name:     "local origin uses oss api v2 path",
			rawURL:   "http://localhost:8288",
			expected: "http://localhost:8288/api/v2",
		},
		{
			name:     "existing v2 path is preserved",
			rawURL:   "https://inngest.example.com/v2",
			expected: "https://inngest.example.com/v2",
		},
		{
			name:     "existing api v2 path is preserved",
			rawURL:   "https://inngest.example.com/api/v2",
			expected: "https://inngest.example.com/api/v2",
		},
		{
			name:     "existing api path is completed",
			rawURL:   "https://inngest.example.com/api",
			expected: "https://inngest.example.com/api/v2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := normalizeAPIURL(tt.rawURL)
			require.NoError(t, err)
			require.Equal(t, tt.expected, actual)
		})
	}
}

func TestNormalizeAPIHostTarget(t *testing.T) {
	tests := []struct {
		name     string
		rawURL   string
		port     int
		expected string
	}{
		{
			name:     "local host adds server port and uses http",
			rawURL:   "localhost",
			port:     9999,
			expected: "http://localhost:9999/api/v2",
		},
		{
			name:     "non-local host without scheme defaults to https",
			rawURL:   "inngest.example.com",
			port:     8288,
			expected: "https://inngest.example.com/api/v2",
		},
		{
			name:     "host with explicit port preserves port",
			rawURL:   "inngest.example.com:9443",
			port:     8288,
			expected: "https://inngest.example.com:9443/api/v2",
		},
		{
			name:     "origin value uses api v2 path",
			rawURL:   "http://127.0.0.1:9999",
			port:     8288,
			expected: "http://127.0.0.1:9999/api/v2",
		},
		{
			name:     "url host without port uses api port",
			rawURL:   "http://127.0.0.1",
			port:     8090,
			expected: "http://127.0.0.1:8090/api/v2",
		},
		{
			name:     "url host with explicit path and missing port uses api port",
			rawURL:   "http://127.0.0.1/v2",
			port:     8090,
			expected: "http://127.0.0.1:8090/v2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := normalizeAPIHostTarget(tt.rawURL, tt.port)
			require.NoError(t, err)
			require.Equal(t, tt.expected, actual)
		})
	}
}

func TestCommandCreatesCancellation(t *testing.T) {
	for _, input := range []string{"flags", "positionals", "body"} {
		t.Run(input, func(t *testing.T) {
			var method, path, query, body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path, query = r.Method, r.URL.Path, r.URL.RawQuery
				data, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				body = string(data)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"data":{"id":"01J00000000000000000000000"}}`))
			}))
			defer srv.Close()
			cmd := Command()
			var out bytes.Buffer
			cmd.Writer = &out
			args := []string{"api", "create-cancellation", "--api-host", srv.URL}
			if input != "positionals" {
				args = append(args, "--app-id", "app", "--function-id", "fn")
			}
			if input == "body" {
				args = append(args, "--body", `{"from":"2026-01-01T00:00:00Z","until":"2026-01-01T01:00:00Z","if":"event.data.cancel == true","name":"cleanup"}`)
			} else {
				args = append(args, "--from", "2026-01-01T00:00:00Z", "--until", "2026-01-01T01:00:00Z", "--if", "event.data.cancel == true", "--name", "cleanup")
			}
			if input == "positionals" {
				args = append(args, "app", "fn")
			}
			require.NoError(t, cmd.Run(t.Context(), args))
			require.Equal(t, http.MethodPost, method)
			require.Equal(t, "/api/v2/apps/app/functions/fn/cancellations", path)
			require.Empty(t, query)
			require.JSONEq(t, `{"from":"2026-01-01T00:00:00Z","until":"2026-01-01T01:00:00Z","if":"event.data.cancel == true","name":"cleanup"}`, body)
			require.JSONEq(t, `{"data":{"id":"01J00000000000000000000000"}}`, out.String())
		})
	}
}

func TestCommandCancellationRequiresFields(t *testing.T) {
	fields := []struct {
		flag, jsonName, value string
	}{
		{"app-id", "appId", "app"},
		{"function-id", "functionId", "fn"},
		{"from", "from", "2026-01-01T00:00:00Z"},
		{"until", "until", "2026-01-01T01:00:00Z"},
	}
	for _, missing := range fields {
		for _, input := range []string{"flags", "body"} {
			t.Run(missing.flag+"/"+input, func(t *testing.T) {
				args := []string{"api", "--api-host", "http://localhost:1", "create-cancellation"}
				body := map[string]any{}
				for _, field := range fields {
					if field.flag == missing.flag {
						continue
					}
					if input == "flags" || field.flag == "app-id" || field.flag == "function-id" {
						args = append(args, "--"+field.flag, field.value)
					} else {
						body[field.jsonName] = field.value
					}
				}
				if input == "body" {
					encoded, err := json.Marshal(body)
					require.NoError(t, err)
					args = append(args, "--body", string(encoded))
				}
				cmd := Command()
				cmd.Writer = &bytes.Buffer{}
				err := cmd.Run(t.Context(), args)
				if missing.flag == "app-id" || missing.flag == "function-id" {
					require.EqualError(t, err, fmt.Sprintf("missing required --%s or positional argument <%s>", missing.flag, missing.flag))
				} else {
					require.EqualError(t, err, fmt.Sprintf("missing required --%s or body field %q", missing.flag, missing.jsonName))
				}
			})
		}
	}
}

func TestCommandReadsEvents(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		args       []string
		query      url.Values
	}{
		{"list-events", "/api/v2/events", []string{"--name", "order/placed", "--name", "order/paid", "--include", "payload", "--limit", "5", "--cursor", "01J00000000000000000000000", "--from", "2026-10-27T11:00:00Z", "--until", "2026-10-27T12:00:00Z"}, url.Values{"name": {"order/placed", "order/paid"}, "include": {"payload"}, "limit": {"5"}, "cursor": {"01J00000000000000000000000"}, "from": {"2026-10-27T11:00:00Z"}, "until": {"2026-10-27T12:00:00Z"}}},
		{"get-event", "/api/v2/events/01J00000000000000000000000", []string{"01J00000000000000000000000", "--include", "payload"}, url.Values{"include": {"payload"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				require.Equal(t, http.MethodGet, r.Method)
				require.Equal(t, tc.path, r.URL.Path)
				require.Equal(t, tc.query, r.URL.Query())
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"id":"01J00000000000000000000000","name":"order/placed"}}`))
			}))
			defer srv.Close()
			cmd := Command()
			var out bytes.Buffer
			cmd.Writer = &out
			args := append([]string{"api", tc.name, "--api-host", srv.URL}, tc.args...)
			require.NoError(t, cmd.Run(t.Context(), args))
			require.Equal(t, 1, calls)
			require.JSONEq(t, `{"data":{"id":"01J00000000000000000000000","name":"order/placed"}}`, out.String())
		})
	}
}

func TestCommandListsFunctionsInEnvironment(t *testing.T) {
	var method, path, env string
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, env, query = r.Method, r.URL.Path, r.Header.Get("X-Inngest-Env"), r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"planner","app":{"id":"agents"},"metadata":{"type":"agent"}}],"page":{"hasMore":false,"limit":50}}`))
	}))
	defer srv.Close()
	cmd := Command()
	var out bytes.Buffer
	cmd.Writer = &out

	require.NoError(t, cmd.Run(t.Context(), []string{"api", "list-functions", "--api-host", srv.URL, "--env", "branch-a", "--metadata-type", "agent", "--archived", "--limit", "50"}))

	require.Equal(t, http.MethodGet, method)
	require.Equal(t, "/api/v2/functions", path)
	require.Equal(t, "branch-a", env)
	require.Equal(t, url.Values{"metadataType": {"agent"}, "archived": {"true"}, "limit": {"50"}}, query)
	require.Contains(t, out.String(), `"metadata"`)

	// the per-app command is unchanged
	cmd = Command()
	cmd.Writer = &out
	require.NoError(t, cmd.Run(t.Context(), []string{"api", "get-functions", "--api-host", srv.URL, "--app-id", "agents"}))
	require.Equal(t, "/api/v2/apps/agents/functions", path)
}

func TestListEventsAcceptsLargePayloadPage(t *testing.T) {
	senderID := strings.Repeat("s", 1024*1024)
	payload := `{"name":"large","id":"` + senderID + `","data":{"value":"` + strings.Repeat("x", 4*1024*1024-1024) + `"}}`
	require.Less(t, len(payload), 5*1024*1024)
	event := `{"id":"01J00000000000000000000000","name":"large","idempotencyKey":"` + senderID + `","payload":` + payload + `}`
	body := `{"data":[` + strings.TrimSuffix(strings.Repeat(event+",", 5), ",") + `],"page":{"hasMore":false,"limit":5}}`
	require.Greater(t, len(body), maxResponseBytes)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v2/events", r.URL.Path)
		require.Equal(t, "payload", r.URL.Query().Get("include"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	cmd := Command()
	var out bytes.Buffer
	cmd.Writer = &out
	require.NoError(t, cmd.Run(t.Context(), []string{"api", "list-events", "--api-host", srv.URL, "--include", "payload", "--raw"}))
	require.Equal(t, body+"\n", out.String())
}

func TestCommandPausesAndResumesFunctions(t *testing.T) {
	for _, action := range []struct{ name, response string }{
		{"pause", `{"data":[{"functionId":"echo","function":{"id":"echo","isPaused":true}},{"functionId":"missing","error":{"code":"not_found","message":"Function not found"}}]}`},
		{"resume", `{"data":[{"functionId":"echo","function":{"id":"echo","isPaused":false}},{"functionId":"missing","error":{"code":"not_found","message":"Function not found"}}]}`},
	} {
		t.Run(action.name, func(t *testing.T) {
			var method, path, body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path = r.Method, r.URL.Path
				data, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				body = string(data)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(action.response))
			}))
			defer srv.Close()
			cmd := Command()
			var out bytes.Buffer
			cmd.Writer = &out
			err := cmd.Run(t.Context(), []string{"api", action.name + "-functions", "--api-host", srv.URL, "--app-id", "app", "--function-ids", "echo", "--function-ids", "missing"})
			require.NoError(t, err)
			require.Equal(t, http.MethodPost, method)
			require.Equal(t, "/api/v2/apps/app/functions/"+action.name, path)
			require.JSONEq(t, `{"functionIds":["echo","missing"]}`, body)
			require.JSONEq(t, action.response, out.String())
		})
	}
}

func TestSubmitFeedbackCommand(t *testing.T) {
	t.Setenv("INNGEST_CONFIG_DIR", t.TempDir())
	var gotBody map[string]any
	var gotPath, gotAgent, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAgent, gotAuth = r.URL.Path, r.UserAgent(), r.Header.Get("Authorization")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"accepted":true}}`))
	}))
	t.Cleanup(srv.Close)
	cmd := Command()
	cmd.Writer = &bytes.Buffer{}
	require.NoError(t, cmd.Run(t.Context(), []string{"api", "--api-host", srv.URL, "--api-key", "test-key",
		"submit-feedback", "--feedback", "More examples please", "--operation", "get_run", "--email", "dev@example.com"}))
	require.Equal(t, "/api/v2/feedback", gotPath)
	require.Equal(t, "Bearer test-key", gotAuth)
	require.True(t, strings.HasPrefix(gotAgent, "inngest-cli/"))
	require.Equal(t, map[string]any{"feedback": "More examples please", "operation": "get_run", "email": "dev@example.com"}, gotBody)
}

func TestGetAccountUsageCommand(t *testing.T) {
	t.Setenv("INNGEST_CONFIG_DIR", t.TempDir())
	const response = `{"data":{"executions":"12500","executionsLimit":"50000","periodStart":"2026-11-01T00:00:00Z","periodEnd":"2026-12-01T00:00:00Z","executionCap":{"limit":"50000","enforced":true},"seats":{"used":"2","limit":"5"},"limits":{"concurrentSteps":"5","workers":"3"}}}`
	var method, path, env, query, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path, env, query = r.Method, r.URL.Path, r.Header.Get("X-Inngest-Env"), r.URL.RawQuery
		data, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		body = string(data)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(response))
	}))
	defer srv.Close()

	cmd := Command()
	var out bytes.Buffer
	cmd.Writer = &out
	require.NoError(t, cmd.Run(t.Context(), []string{"api", "get-account-usage", "--api-host", srv.URL}))
	require.Equal(t, http.MethodGet, method)
	require.Equal(t, "/api/v2/account/usage", path)
	require.Empty(t, env)
	require.Empty(t, query)
	require.Empty(t, body)
	require.JSONEq(t, response, out.String())
}

func TestUpdateWebhookCommand(t *testing.T) {
	t.Setenv("INNGEST_CONFIG_DIR", t.TempDir())
	const id = "11111111-1111-1111-1111-111111111111"
	const response = `{"data":{"id":"11111111-1111-1111-1111-111111111111","name":"Renamed"}}`
	for _, tc := range []struct {
		name, body string
		flags      []string
	}{
		{"name only", `{"name":"Renamed"}`, []string{"--name", "Renamed"}},
		{"transform only", `{"transform":"return evt;"}`, []string{"--transform", "return evt;"}},
		{"both fields", `{"name":"Renamed","transform":"return evt;"}`, []string{"--name", "Renamed", "--transform", "return evt;"}},
		{"empty name", `{"name":""}`, []string{"--name", ""}},
		{"empty transform", `{"transform":""}`, []string{"--transform", ""}},
		{"response only", `{"response":"function respond() { return {status: 200, body: 'ok'}; }"}`, []string{"--response", "function respond() { return {status: 200, body: 'ok'}; }"}},
		{"clear response", `{"response":""}`, []string{"--response", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var method, path, env, body string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path, env = r.Method, r.URL.Path, r.Header.Get("X-Inngest-Env")
				data, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				body = string(data)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(response))
			}))
			defer srv.Close()
			cmd := Command()
			var out bytes.Buffer
			cmd.Writer = &out
			args := []string{"api", "update-webhook", "--api-host", srv.URL, "--env", "production"}
			args = append(args, tc.flags...)
			args = append(args, id)
			require.NoError(t, cmd.Run(t.Context(), args))
			require.Equal(t, http.MethodPost, method)
			require.Equal(t, "/api/v2/webhooks/"+id, path)
			require.Equal(t, "production", env)
			require.JSONEq(t, tc.body, body)
			require.JSONEq(t, response, out.String())
		})
	}
}

func TestWebhookCommandsUseCanonicalPath(t *testing.T) {
	t.Setenv("INNGEST_CONFIG_DIR", t.TempDir())
	for _, tc := range []struct {
		command, method string
		flags           []string
	}{
		{"create-webhook", http.MethodPost, []string{"--name", "hook", "--transform", "function transform(e) { return e; }"}},
		{"get-webhooks", http.MethodGet, nil},
	} {
		t.Run(tc.command, func(t *testing.T) {
			var method, path, env string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path, env = r.Method, r.URL.Path, r.Header.Get("X-Inngest-Env")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[]}`))
			}))
			defer srv.Close()
			cmd := Command()
			cmd.Writer = io.Discard
			args := []string{"api", tc.command, "--api-host", srv.URL, "--env", "production"}
			require.NoError(t, cmd.Run(t.Context(), append(args, tc.flags...)))
			require.Equal(t, tc.method, method)
			require.Equal(t, "/api/v2/webhooks", path)
			require.Equal(t, "production", env)
		})
	}
}
