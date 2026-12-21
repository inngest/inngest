// Insights SQL behind the agents and threads pages. Shared so the dev server
// and the Cloud dashboard read the same shapes; each app supplies only the
// transport that runs the SQL.
import type { ThreadRunRow, ThreadStepRow } from './threadTypes';

export type { ThreadRunRow, ThreadStepRow };

export function sqlString(value: string): string {
  return `'${value.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}'`;
}

// Dev server and Cloud Insights differ. The dev server has `function_slug`,
// `app_name` and dotted access to the nested `sessions` column. Cloud has
// `function_id` and `app_id` (already slug and name strings) and only accepts
// `ARRAY JOIN sessions AS <alias>`. Result columns keep the dev server names.
export type SqlScope = {
  functionColumn: string;
  appColumn: string;
  cloud: boolean;
};

export const devServerScope: SqlScope = {
  functionColumn: 'function_slug',
  appColumn: 'app_name',
  cloud: false,
};

export const cloudScope: SqlScope = {
  functionColumn: 'function_id',
  appColumn: 'app_id',
  cloud: true,
};

function aliased(column: string, alias: string): string {
  return column === alias ? column : `${column} AS ${alias}`;
}

// Drops the thread-object functions, whose slugs end in `-thread`.
function notThreadFn(scope: SqlScope): string {
  return `${scope.functionColumn} NOT LIKE '%-thread'`;
}

// One row per top-level thread: the runs of a thread and of every agent it
// started share the `agent_session` session.
// Aliases must not shadow a column another aggregate reads.
export const threadsSql = (scope: SqlScope = devServerScope) => `
SELECT
  ${scope.cloud ? 's.id' : "sessions.id[indexOf(sessions.key, 'agent_session')]"} AS thread,
  count() AS runs,
  countIf(status = 'Failed') AS failed_runs,
  countIf(ended_at IS NULL) AS open_runs,
  argMax(status, queued_at) AS last_status,
  argMin(${scope.functionColumn}, queued_at) AS lead_agent,
  argMin(${scope.appColumn}, queued_at) AS app,
  sum(dateDiff('millisecond', started_at, ended_at)) AS run_ms,
  min(queued_at) AS first_queued_at,
  max(coalesce(ended_at, started_at, queued_at)) AS last_activity_at
FROM runs${scope.cloud ? ' ARRAY JOIN sessions AS s' : ''}
WHERE ${
  scope.cloud ? "s.key = 'agent_session'" : "has(sessions.key, 'agent_session')"
} AND ${notThreadFn(scope)}
GROUP BY thread
ORDER BY last_activity_at DESC
LIMIT 200
`;

export type ThreadsRow = {
  thread: string;
  runs: number;
  failed_runs: number;
  open_runs: number;
  last_status: string;
  lead_agent: string;
  app: string;
  run_ms: number | null;
  first_queued_at: string;
  last_activity_at: string;
};

// Tool steps have ids `agent:<turn>.<index>:<tool>`, model steps `agent:model:<n>`.
export const threadToolCallsSql = (scope: SqlScope = devServerScope) =>
  scope.cloud
    ? `
SELECT
  sess.id AS thread,
  uniqExactIf(concat(s.run_id, extract(s.id, '^agent:([0-9]+\\.[0-9]+):')), s.id NOT LIKE 'agent:model:%') AS tool_calls
FROM step_attempts s JOIN runs r ON r.id = s.run_id ARRAY JOIN sessions AS sess
WHERE sess.key = 'agent_session' AND s.id LIKE 'agent:%'
GROUP BY thread
`
    : `
SELECT
  r.sessions.id[indexOf(r.sessions.key, 'agent_session')] AS thread,
  uniqExactIf(concat(s.run_id, extract(s.id, '^agent:([0-9]+\\.[0-9]+):')), s.id NOT LIKE 'agent:model:%') AS tool_calls
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE has(r.sessions.key, 'agent_session') AND s.id LIKE 'agent:%'
GROUP BY thread
`;

export type ThreadToolsRow = { thread: string; tool_calls: number };

export const agentStatsSql = (scope: SqlScope = devServerScope) => `
SELECT
  ${aliased(scope.functionColumn, 'function_slug')},
  argMax(${scope.appColumn}, queued_at) AS app,
  uniqExact(${
    scope.cloud ? 's.id' : "sessions.id[indexOf(sessions.key, 'agent_thread')]"
  }) AS threads,
  count() AS runs,
  countIf(status = 'Failed') AS failed_runs,
  max(coalesce(ended_at, started_at, queued_at)) AS last_activity_at
FROM runs${scope.cloud ? ' ARRAY JOIN sessions AS s' : ''}
WHERE ${
  scope.cloud
    ? `s.key = 'agent_thread' AND ${notThreadFn(scope)}`
    : "has(sessions.key, 'agent_thread')"
}
GROUP BY function_slug
`;

export type AgentStatsRow = {
  function_slug: string;
  app: string;
  threads: number;
  runs: number;
  failed_runs: number;
  last_activity_at: string | null;
};

export const agentStepsSql = (scope: SqlScope = devServerScope) => `
SELECT
  r.${scope.functionColumn} AS fn,
  avgIf(dateDiff('millisecond', s.started_at, s.ended_at), s.id LIKE 'agent:model:%') AS model_ms,
  uniqExactIf(concat(s.run_id, extract(s.id, '^agent:([0-9]+\\.[0-9]+):')), s.id NOT LIKE 'agent:model:%') AS tool_calls
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE s.id LIKE 'agent:%'
GROUP BY fn
`;

export type AgentStepsRow = {
  fn: string;
  model_ms: number | null;
  tool_calls: number;
};

// Every agent run in the thread, including the runs of agents it started.
function threadRuns(key: string, scope: SqlScope): string {
  return scope.cloud
    ? `id IN (SELECT id FROM runs ARRAY JOIN sessions AS s WHERE s.key = 'agent_session' AND s.id = ${sqlString(
        key
      )}) AND ${notThreadFn(scope)}`
    : `sessions.id[indexOf(sessions.key, 'agent_session')] = ${sqlString(key)} AND ${notThreadFn(
        scope
      )}`;
}

export function threadRunsSql(key: string, scope: SqlScope = devServerScope): string {
  if (scope.cloud) {
    // Runs carry several session pairs: collapse them to one row per run.
    return `
SELECT id,
  any(${scope.functionColumn}) AS function_slug,
  any(${scope.appColumn}) AS app_name,
  any(status) AS status,
  any(queued_at) AS queued_at,
  any(started_at) AS started_at,
  any(ended_at) AS ended_at,
  any(error) AS error,
  anyIf(t.id, t.key = 'agent_thread') AS thread_key
FROM runs ARRAY JOIN sessions AS t
WHERE ${threadRuns(key, scope)}
GROUP BY id
ORDER BY queued_at
LIMIT 500
`;
  }
  return `
SELECT id, ${aliased(scope.functionColumn, 'function_slug')}, ${aliased(
    scope.appColumn,
    'app_name'
  )}, status, queued_at, started_at,
  ended_at, error,
  sessions.id[indexOf(sessions.key, 'agent_thread')] AS thread_key
FROM runs
WHERE ${threadRuns(key, scope)}
ORDER BY queued_at
LIMIT 500
`;
}

export function threadStepsSql(key: string, scope: SqlScope = devServerScope): string {
  const runIds = scope.cloud
    ? `SELECT id FROM runs ARRAY JOIN sessions AS s WHERE s.key = 'agent_session' AND s.id = ${sqlString(
        key
      )} AND ${notThreadFn(scope)}`
    : `SELECT id FROM runs WHERE ${threadRuns(key, scope)}`;
  return `
SELECT run_id, id, name, type, attempt, status, started_at, ended_at,
  output, error
FROM step_attempts
WHERE run_id IN (${runIds})
ORDER BY started_at, attempt
LIMIT ${scope.cloud ? 1000 : 5000}
`;
}
