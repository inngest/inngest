---
TITLE: Dev Server Session Telemetry
AUTHOR: Tony HB
STATUS: Active
---

# Dev server session telemetry: `cli/dev.session`

## Goal

Send one event that summarises an `inngest dev` session: apps and functions
registered, what ran, flow control used, objects vs regular functions, serve vs
connect, and the API endpoints hit.  Send it every 30 minutes and when the dev
server quits.

## Decisions

- **Snapshots are cumulative.**  Every event has totals since the session
  started, the same `session_id`, and an increasing `sequence`.  Queries take the
  highest `sequence` per `session_id`.  Do not sum events.  A killed process
  loses at most the last 30 minutes.
- **The session ID is a new ULID per process.**  It is never stored.
  `device_id` already links the sessions of one machine.
- **Registration data is read from the database when the event is sent.**
  `GetApps` and `GetFunctions` cover serve, connect, and API-mode apps.  Apps
  reach the database by two paths (`devapi.register` and the checkpoint API's
  `upsertSyncData`), so hooks would need both.
- **Runs and endpoints are counted in memory.**  Runs are counted per function
  ID, then joined to the function config when the event is sent.  The join gives
  runs by function type and connection method.
- **Counts only.**  No app names, function names, event names, URLs, keys, or
  expressions.  Endpoints are route patterns: the raw path `/e/{key}` has the
  event key in it.
- **`inngest dev` only.**  `inngest start` also calls `devserver.New`.  It does
  not set `StartOpts.Session`, so nothing is tracked.
- **Existing opt-outs apply.**  `DO_NOT_TRACK`, untagged dev builds, and
  `CI=true` send nothing.

## Payload

The standard `tel.Metadata` fields stay at the top level.  This is `context`:

```json
{
  "session_id": "01KD...",
  "sequence": 3,
  "reason": "tick | shutdown",
  "started_at": 1798000000000,
  "duration_ms": 5400000,
  "used_agent": true,
  "used_object": false,
  "used_mcp": true,
  "apps": {
    "total": 2,
    "by_method": { "serve": 1, "connect": 1 },
    "by_sdk": { "js": 2 },
    "by_framework": { "nextjs": 1 }
  },
  "functions": {
    "total": 14,
    "ran": 5,
    "by_type": { "function": 12, "agent": 1, "agent_thread": 1 },
    "by_method": { "serve": 10, "connect": 4 }
  },
  "flow_control": ["debounce", "step_concurrency", "throttle"],
  "runs": {
    "scheduled": 120,
    "completed": 110,
    "failed": 6,
    "cancelled": 1,
    "by_type": { "function": 90, "agent": 10, "agent_thread": 20 },
    "by_method": { "serve": 90, "connect": 30 }
  },
  "mcp": {
    "clients": ["claude-code"],
    "tools": { "get_run": 12, "send_event": 3 }
  },
  "endpoints": {
    "POST /e/{key}": 118,
    "GET /v1/runs/{runID}": 4,
    "POST /v2/apps/{app_id}/functions/{function_id}/invoke": 2
  }
}
```

- `flow_control` is the sorted list of features that at least one registered
  function configures.  It has no counts.  Values: `step_concurrency`, `fn_concurrency`, `rate_limit`,
  `throttle`, `debounce`, `batch`, `priority`, `singleton`, `idempotency`.
- Types: `function`, `object`, `fsm`, `agent`, `agent_thread`.
- `used_agent`: a registered function is an agent made with
  `createAgents(client).agent()`.
- `used_object`: a registered function is an object made with `createObject`.
  Agent threads do not count.  `createFSM` shows as `fsm` in `by_type`.
- `used_mcp`: a client called at least one tool on the dev server's own MCP
  server.  Connecting without a tool call does not count.
- The runs breakdowns count scheduled runs.  A run whose function was removed
  mid-session is counted as `unknown`.
- The inngestgo event `ID` is `<session_id>-<sequence>`, so a retried send does
  not create a second event.

## Traps

1. **The first Ctrl-C kills the process.**  `inngest dev` without `--duckdb` or
   `--clickhouse` calls `ExitAfterSignals(1)`, which calls `os.Exit(0)` and races
   the graceful stop in `devserver.New`.  A final send in a stop hook is lost.
2. **`tel` cannot bound a send.**  `client.Send` ignores its context and retries
   5 times.  `tel.Wait` has no timeout.  Offline, quitting would hang.
3. **Closing the terminal sends SIGHUP.**  Nothing handles it, so the process
   dies without a final event.
4. **Stored concurrency is not what the user wrote.**
   `registration.ProcessFunctions` adds a limit of 1 to every object and an
   app-scoped entry to every connect function.  Without a filter, any
   object or connect function puts `fn_concurrency` in the list.
5. **chi hides v2 routes.**  The v2 API is one grpc-gateway handler, so
   `RoutePattern()` returns `/v2/*` for every v2 endpoint.
6. **`API.Use` after `NewAPI` panics.**  `NewAPI` has added routes by then.
7. **`INNGEST_DEV` redirects telemetry.**  With it set in the shell, the `tel`
   client sends to the local dev server.  This affects every current `tel` event.

8. **Agents do not use the `agent` object kind.**  The JS SDK registers an agent as
   a plain function with `metadata.type = "agent"`, plus a thread made with
   `createObject` that has `metadata.type = "thread"`.  Without a filter, every
   agent sets `used_object`.  The metadata was merged in inngest-js #1946 on
   2026-12-23.  Older SDKs send none, so also treat an object triggered by
   `agent/thread.append` as an agent thread, and set `used_agent` from it.
9. **Agent metadata has user content.**  It includes the system prompt and the
   model name.  Read only `metadata.type`.

## Design

`pkg/devserver/session.go` has the `Session` type.  All methods accept a nil
receiver.

- `NewSession()` creates the ID and start time.  `cmd/devserver` calls it and
  sets `StartOpts.Session` (`json:"-"`, because `/dev` returns `StartOpts`).
- `Session.Middleware` calls the next handler, then counts
  `method + RoutePattern()`.  It does not wrap the `ResponseWriter`, so SSE and
  WebSockets still work.  It skips static files and the UI fallback.
- `Session.listener()` returns an `execution.LifecycleListener` that counts
  `OnFunctionScheduled`, `OnFunctionFinished`, and `OnFunctionCancelled`.  Sync
  runs also call `OnFunctionScheduled`.
- `Session.mcpMiddleware` is added to the MCP server with
  `AddReceivingMiddleware`.  It counts `tools/call` by tool name, only for tools
  that the server has, and records the client name from the MCP session.  It does
  not read arguments.  `listServerTools` never calls a tool, so it is not counted.
- `Session.run(ctx, data)` stores the `cqrs.Manager` and sends every 30 minutes.
- `Session.Finish()` sends the `shutdown` event through a `sync.Once` and waits at
  most 1 second in total, including the database read.  It does nothing if the
  server never started.

Quit order:

- `New` calls `Finish` after the signal select and before `app.Stop`, so the
  database is still open.
- `ExitAfterSignals(count, beforeExit...)` calls `Finish` before `os.Exit`.
  `sync.Once` makes the second caller wait for the first, so neither path exits
  mid-send.
- For SIGHUP, `inngest dev` calls `Finish` and exits with code 129.  It skips
  this when `signal.Ignored(SIGHUP)` is true, so `nohup inngest dev` keeps
  running.

## Work

### 1. `pkg/api/tel`

- [x] Add `SendAndWait(ctx, event)`, which returns when the send ends or ctx is
      done.  Do not add it to the package WaitGroup, or `tel.Wait` in
      `cmd/root.go` removes the 1 second limit.
- [x] Set `Dev` to false on the client, so `INNGEST_DEV` does not redirect
      telemetry.  Separate commit, because it changes current events.
- [x] Test the timeout against a server that never responds, and each opt-out.

### 2. Session and snapshot

- [x] Add `Session`, the counters, and the typed payload.
- [x] Build the snapshot from `GetApps` and `GetFunctions`.  Skip apps with no
      name: these are placeholders for URLs that never synced.
- [x] Build the `flow_control` list.  Ignore app-scoped `Fn` entries, and all `Fn`
      entries on objects.
- [x] Classify function types from `Object.Kind`, `metadata.type`, and the thread
      trigger.  Set `used_agent` and `used_object`.
- [x] Table tests for each feature, each function type, connect functions with no
      user concurrency, and an agent from an SDK with and without metadata.
- [x] Test that a snapshot of an app with distinctive names, URLs, and keys has
      none of those strings in its JSON.

### 3. Runs and endpoints

- [x] Add the listener to `WithLifecycleListeners` in `newExecutor`.
- [x] Add `Middleware` to `api.Options` and `api.APIServiceOptions`, applied in
      `NewAPI` before the routes.
- [x] Resolve v2 patterns with a chi router built from `apiv2endpoint.Discover()`.
      Report `/api/v2` as `/v2`.  Use `/v2/*` when nothing matches.
- [x] Test `/e/{key}`, a v1 route, both v2 prefixes, an unknown path, and an SSE
      response that must still flush.

- [x] Add the MCP middleware.  Test a known tool, an unknown tool, and a client
      that only lists tools.

### 4. Lifecycle

- [x] Start `run` after `app.Start`, and call `Finish` before `app.Stop`.
- [x] Add `beforeExit` to `ExitAfterSignals`.  `inngest start` passes nothing.
- [x] Handle SIGHUP in `inngest dev`.
- [x] Test the ticker with an injected interval, and concurrent `Finish` calls.

### 5. Verify with a real binary

- [x] Build with `version.Version` set through ldflags, because untagged dev
      builds send nothing.  Point `INNGEST_EVENT_API_BASE_URL` at a local capture
      server.
- [x] Register one serve app and one connect app with simulated sync requests.
      Check the event after SIGINT, SIGTERM, and SIGHUP, and SIGINT with
      `--duckdb`.
- [ ] Repeat with a real SDK app, an agent, and an MCP client.
- [x] Check that Ctrl-C exits in about 1 second when the capture server hangs.
- [x] Run tests and lint for the changed packages.
- [ ] Run `make test` in CI.

## Limits

- `endpoints` includes traffic that the user did not cause: UI polling of
  `/v0/gql`, SDK syncs, and the server's own `/dev/traces`.  Use it for which
  endpoints were hit, not for how much they were used.
- A streaming request is counted when it ends.  One that is open at quit is not
  counted.
- MCP tools call the v2 API in process, so those calls are in `mcp.tools` and not
  under their v2 routes in `endpoints`.
- AgentKit's `createAgent` is a different API.  It registers nothing by itself, and
  its server registers plain functions, so it does not set `used_agent`.
- MCP servers that a user's own agents connect to are not visible here.
- With `--persist`, `apps` and `functions` include those from earlier sessions.
  `functions.ran` and `runs` are for this session only.
- An app removed mid-session is not in later snapshots.
- SIGKILL and crashes send no `shutdown` event.

## Release note

The dev server sends a usage summary every 30 minutes and on exit.  It has counts,
SDK languages, frameworks, API route patterns, and MCP client and tool names, with the same device ID and
account ID as existing CLI telemetry.  It has no app, function, or event names.
Set `DO_NOT_TRACK=1` to turn off telemetry.
