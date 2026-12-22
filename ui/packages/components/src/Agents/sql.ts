// Insights SQL behind the agents and threads pages. Shared so the dev server
// and the Cloud dashboard read the same shapes; each app supplies only the
// transport that runs the SQL.
import { pageSize, stepsAfterSql, type StepsAfter } from './threadReader';
import type { ThreadRunRow, ThreadStepRow } from './threadTypes';
import {
  cloudThreadsScope,
  devServerThreadsScope,
  sinceSql,
  type ThreadsScope,
} from './threadsQuery';

export type { ThreadRunRow, ThreadStepRow };

export function sqlString(value: string): string {
  return `'${value.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}'`;
}

// Dev server and Cloud Insights differ. The dev server has `function_slug`,
// `app_name` and dotted access to the nested `sessions` column. Cloud has
// `function_id` and `app_id` (already slug and name strings) and only accepts
// `ARRAY JOIN sessions AS <alias>`. Result columns keep the dev server names.
export type SqlScope = ThreadsScope;
export const devServerScope = devServerThreadsScope;
export const cloudScope = cloudThreadsScope;

function aliased(column: string, alias: string): string {
  return column === alias ? column : `${column} AS ${alias}`;
}

// Drops the thread-object functions, whose slugs end in `-thread`.
function notThreadFn(scope: SqlScope): string {
  return `${scope.functionColumn} NOT LIKE '%-thread'`;
}

// Limits a query to runs queued inside the time window; all time adds nothing.
function since(column: string, time: string, now: number): string {
  const cutoff = sinceSql(time, now);
  return cutoff ? ` AND ${column} >= ${cutoff}` : '';
}

// Threads are counted by `agent_session`, the top-level thread a run belongs
// to, so an agent's count is the number of threads it took part in. The time
// window bounds the counts; last activity is the agent's latest ever, or the
// latest within `historyDays` where the account only keeps that much.
export const agentStatsSql = (
  scope: SqlScope = devServerScope,
  time = '',
  now = Date.now(),
  historyDays?: number
) => {
  const kept = historyDays
    ? ` AND queued_at >= toDateTime64('${new Date(now - historyDays * 86_400_000)
        .toISOString()
        .replace('T', ' ')
        .replace('Z', '')}', 3, 'UTC')`
    : '';
  const inWindow = `queued_at >= ${sinceSql(time, now) ?? 'toDateTime64(0, 3)'}`;
  return `
SELECT
  ${aliased(scope.functionColumn, 'function_slug')},
  argMax(${scope.appColumn}, queued_at) AS app,
  uniqExactIf(${
    scope.cloud ? 's.id' : "sessions.id[indexOf(sessions.key, 'agent_session')]"
  }, ${inWindow}) AS threads,
  countIf(${inWindow}) AS runs,
  countIf(status = 'Failed' AND ${inWindow}) AS failed_runs,
  max(coalesce(ended_at, started_at, queued_at)) AS last_activity_at
FROM runs${scope.cloud ? ' ARRAY JOIN sessions AS s' : ''}
WHERE ${
    scope.cloud ? "s.key = 'agent_session'" : "has(sessions.key, 'agent_session')"
  } AND ${notThreadFn(scope)}${kept}
GROUP BY function_slug
`;
};

export type AgentStatsRow = {
  function_slug: string;
  app: string;
  threads: number;
  runs: number;
  failed_runs: number;
  last_activity_at: string | null;
};

export const agentStepsSql = (scope: SqlScope = devServerScope, time = '', now = Date.now()) => `
SELECT
  r.${scope.functionColumn} AS fn,
  avgIf(dateDiff('millisecond', s.started_at, s.ended_at), s.id LIKE 'agent:model:%') AS model_ms,
  uniqExactIf(concat(s.run_id, extract(s.id, '^agent:([0-9]+\\.[0-9]+):')), s.id NOT LIKE 'agent:model:%') AS tool_calls
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE s.id LIKE 'agent:%'${since('r.queued_at', time, now)}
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
  toUnixTimestamp64Milli(any(queued_at)) AS queued_at,
  toUnixTimestamp64Milli(any(started_at)) AS started_at,
  toUnixTimestamp64Milli(any(ended_at)) AS ended_at,
  any(error) AS error,
  anyIf(t.id, t.key = 'agent_thread') AS thread_key
FROM runs ARRAY JOIN sessions AS t
WHERE ${threadRuns(key, scope)}
GROUP BY id
ORDER BY queued_at
LIMIT ${pageSize}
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
LIMIT ${pageSize}
`;
}

// One page of the steps of the given runs, in the order they finished, for
// `createThreadReader`. The table is aliased because a result column that
// shares a name with a table column hides it from the rest of the query.
export function threadStepsSql(
  runIds: string[],
  after: StepsAfter | undefined,
  scope: SqlScope = devServerScope
): string {
  // Cloud Insights prints timestamps to the second, which loses step order
  // and durations, so read them as epoch milliseconds there.
  const stepTime = (column: string) =>
    scope.cloud ? `toUnixTimestamp64Milli(s.${column}) AS ${column}` : `s.${column} AS ${column}`;
  return `
SELECT s.run_id AS run_id, s.id AS id, s.name AS name, s.type AS type, s.attempt AS attempt,
  s.status AS status, ${stepTime('started_at')}, ${stepTime('ended_at')},
  s.output AS output, s.error AS error
FROM step_attempts s
WHERE s.run_id IN (${runIds.map(sqlString).join(', ')})${stepsAfterSql(after, sqlString)}
ORDER BY s.ended_at, s.run_id, s.id, s.attempt
LIMIT ${pageSize}
`;
}
