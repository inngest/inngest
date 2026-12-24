// Insights SQL for the threads list. Filters, sorting and the totals all run
// in the query, so they cover every thread and not only the rows on screen.
import type { ThreadSummary } from './types';

// Dev server and Cloud Insights name the function and app columns differently,
// and Cloud only reads the nested `sessions` column through an ARRAY JOIN.
export type ThreadsScope = {
  functionColumn: string;
  appColumn: string;
  cloud: boolean;
};

export const devServerThreadsScope: ThreadsScope = {
  functionColumn: 'function_slug',
  appColumn: 'app_name',
  cloud: false,
};

export const cloudThreadsScope: ThreadsScope = {
  functionColumn: 'function_id',
  appColumn: 'app_id',
  cloud: true,
};

export type ThreadFilters = {
  // '' | '1h' | '24h' | '7d'
  time: string;
  // '' | 'Running' | 'Failed' | 'Cancelled' | 'Completed' | 'Attention'
  status: string;
  // Function slug of an agent that ran in the thread; with `includeAsked`, its lead.
  agent: string;
  search: string;
  // Name of a tool some agent in the thread called.
  tool?: string;
  // An agent's own page: also list the threads other agents started on `agent`.
  includeAsked?: boolean;
  // '' | 'events' | 'agent', read only with `includeAsked`.
  startedBy?: string;
};

// What the list opens with, and what "Clear filters" returns to.
export const defaultTime = '24h';
export const defaultThreadFilters: ThreadFilters = {
  time: defaultTime,
  status: '',
  agent: '',
  search: '',
};

export const timeOptions = [
  { value: '1h', label: 'Last hour' },
  { value: '24h', label: 'Last 24 hours' },
  { value: '7d', label: 'Last 7 days' },
  { value: '', label: 'All time' },
];

export type ThreadSort = { id: 'runs' | 'runMs' | 'lastActivity'; desc: boolean };

export const defaultThreadSort: ThreadSort = { id: 'lastActivity', desc: true };

export const threadsLimit = 200;

const windowMs: Record<string, number> = {
  '1h': 3_600_000,
  '24h': 86_400_000,
  '7d': 604_800_000,
};

const sortColumns: Record<ThreadSort['id'], string> = {
  runs: 'runs',
  runMs: 'run_ms',
  lastActivity: 'last_activity_at',
};

export const statusConditions: Record<string, string> = {
  Running: 'open_runs > 0',
  Failed: "open_runs = 0 AND last_status = 'Failed'",
  Cancelled: "open_runs = 0 AND last_status = 'Cancelled'",
  Completed: "open_runs = 0 AND last_status NOT IN ('Failed', 'Cancelled')",
  // Failed or cancelled.
  Attention: "open_runs = 0 AND last_status IN ('Failed', 'Cancelled')",
};

// The start of a time window as SQL, or nothing for all time.
export function sinceSql(time: string, now: number = Date.now()): string | undefined {
  const window = windowMs[time];
  if (!window) return undefined;
  return timeSql(now - window);
}

function timeSql(at: number): string {
  return `toDateTime64('${new Date(at)
    .toISOString()
    .replace('T', ' ')
    .replace('Z', '')}', 3, 'UTC')`;
}

// The `time` search param: absent is the default window, `all` is all time.
export function timeFromSearch(value: string | undefined): string {
  if (value === 'all') return '';
  return value && value in windowMs ? value : defaultTime;
}

export function timeToSearch(time: string): string | undefined {
  return time === defaultTime ? undefined : time || 'all';
}

export function quote(value: string): string {
  return `'${value.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}'`;
}

// Each step of a thread's runs, as `s`, with the thread's key to select.
function threadSteps(scope: ThreadsScope) {
  return scope.cloud
    ? {
        thread: 'sess.id',
        from: 'FROM step_attempts s JOIN runs r ON r.id = s.run_id ARRAY JOIN sessions AS sess',
        inSession: "sess.key = 'agent_session'",
      }
    : {
        thread: "r.sessions.id[indexOf(r.sessions.key, 'agent_session')]",
        from: 'FROM step_attempts s JOIN runs r ON r.id = s.run_id',
        inSession: "has(r.sessions.key, 'agent_session')",
      };
}

// The same for the threads other agents started, keyed by their own key and
// holding only their own agent's runs. Dev server only.
const askedSteps = {
  thread: "r.sessions.id[indexOf(r.sessions.key, 'agent_thread')]",
  from: 'FROM step_attempts s JOIN runs r ON r.id = s.run_id',
  inSession: "has(r.sessions.key, 'agent_session')",
};

function stepsFor(scope: ThreadsScope, asked: boolean) {
  if (!asked) return threadSteps(scope);
  return { ...askedSteps, inSession: `${askedSteps.inSession} AND ${startedByAgent('r.')}` };
}

function threadsCalling(scope: ThreadsScope, tool: string, asked = false): string {
  const { thread, from, inSession } = stepsFor(scope, asked);
  return `SELECT ${thread} ${from} WHERE ${inSession} AND s.id LIKE 'agent:%' AND extract(s.id, '^agent:[0-9]+\\.[0-9]+:([^:]+)') = ${quote(
    tool
  )}`;
}

// What the model calls cost, as each call's step recorded it. A model with no
// price records none.
export const stepCostSql =
  "sumIf(JSONExtractFloat(toString(s.output), 'usd'), s.id LIKE 'agent:model:%')";

// `asked` reads threads other agents started, each by its own key.
export function threadCostSql(scope: ThreadsScope, threads: string[], asked = false): string {
  const { thread, from, inSession } = stepsFor(scope, asked);
  return `
SELECT ${thread} AS thread, ${stepCostSql} AS cost_usd
${from}
WHERE ${inSession} AND ${thread} IN (${threads.map(quote).join(', ')}) AND s.id LIKE 'agent:model:%'
GROUP BY thread
`;
}

// The cost of every thread the totals count.
export function totalCostSql(
  scope: ThreadsScope,
  filters: ThreadFilters,
  now: number = Date.now()
): string {
  const { thread, from, inSession } = threadSteps(scope);
  return `
SELECT ${stepCostSql} AS cost_usd
${from}
WHERE ${inSession} AND s.id LIKE 'agent:model:%' AND ${thread} IN (SELECT thread FROM (${grouped(
    scope,
    filters,
    false,
    now
  )}
))
`;
}

export type ThreadCostRow = { thread: string; cost_usd: number | null };

// Whether a run belongs to a thread another agent started: its thread's key then
// names the run's own function. Such runs are steps of the conversation, not
// runs of it.
export function startedByAgent(run = ''): string {
  const thread = `${run}sessions.id[indexOf(${run}sessions.key, 'agent_thread')]`;
  return `(${thread} != ${run}sessions.id[indexOf(${run}sessions.key, 'agent_session')] AND replaceOne(splitByChar(':', ${thread})[1], '/', '-') = ${run}function_slug)`;
}

function runColumns(scope: ThreadsScope, now: number) {
  return `  countIf(status = 'Failed') AS failed_runs,
  countIf(ended_at IS NULL) AS open_runs,
  argMax(status, queued_at) AS last_status,
  argMin(${scope.functionColumn}, queued_at) AS lead_agent,
  argMin(${scope.appColumn}, queued_at) AS app,
  sum(dateDiff('millisecond', started_at, coalesce(ended_at, ${timeSql(now)}))) AS run_ms,
  min(queued_at) AS first_queued_at,
  max(coalesce(ended_at, started_at, queued_at)) AS last_activity_at`;
}

// The conditions on a grouped thread that both kinds of thread share.
function conditions(filters: ThreadFilters, withStatus: boolean, now: number): string[] {
  const having: string[] = [];
  const since = sinceSql(filters.time, now);
  if (since) having.push(`last_activity_at >= ${since}`);
  const status = withStatus ? statusConditions[filters.status] : undefined;
  if (status) having.push(`(${status})`);
  return having;
}

const havingSql = (having: string[]) =>
  having.length > 0 ? `\nHAVING ${having.join(' AND ')}` : '';

// Lists shorten long IDs with "…", so what is copied off a row has to match too.
function contains(column: string, needle: string) {
  const parts = needle.split('…').filter(Boolean);
  return (parts.length > 0 ? parts : [needle])
    .map((part) => `positionCaseInsensitive(${column}, ${quote(part)}) > 0`)
    .join(' AND ');
}

// One row per top-level thread: the runs of a thread and of every agent it
// started share the `agent_session` session. The thread-object functions,
// whose slugs end in `-thread`, are left out.
// Aliases must not shadow a column another aggregate reads.
function grouped(
  scope: ThreadsScope,
  filters: ThreadFilters,
  withStatus: boolean,
  now: number,
  // A column to line up with the threads other agents started.
  parent = ''
) {
  const having = conditions(filters, withStatus, now);
  if (filters.agent) {
    // An agent's own page lists the threads it was asked in as their own rows.
    having.push(
      filters.includeAsked
        ? `lead_agent = ${quote(filters.agent)}`
        : `countIf(${scope.functionColumn} = ${quote(filters.agent)}) > 0`
    );
  }
  const needle = filters.search.trim();
  if (needle) having.push(contains('thread', needle));
  if (filters.tool) having.push(`thread IN (${threadsCalling(scope, filters.tool)})`);

  return `
SELECT
  ${
    scope.cloud ? 's.id' : "sessions.id[indexOf(sessions.key, 'agent_session')]"
  } AS thread,${parent}
  ${scope.cloud ? 'count()' : `countIf(NOT ${startedByAgent()})`} AS runs,
${runColumns(scope, now)}
FROM runs${scope.cloud ? ' ARRAY JOIN sessions AS s' : ''}
WHERE ${scope.cloud ? "s.key = 'agent_session'" : "has(sessions.key, 'agent_session')"}
  AND ${scope.functionColumn} NOT LIKE '%-thread'
GROUP BY thread${havingSql(having)}`;
}

// One row per thread another agent started: only that thread's runs of the agent
// it was started on. Dev server only.
function groupedAsked(
  scope: ThreadsScope,
  filters: ThreadFilters,
  withStatus: boolean,
  now: number
) {
  const having = conditions(filters, withStatus, now);
  const needle = filters.search.trim();
  if (needle) {
    having.push(`(${contains('thread', needle)} OR ${contains('parent_thread', needle)})`);
  }
  if (filters.tool) having.push(`thread IN (${threadsCalling(scope, filters.tool, true)})`);

  return `
SELECT
  sessions.id[indexOf(sessions.key, 'agent_thread')] AS thread,
  any(sessions.id[indexOf(sessions.key, 'agent_session')]) AS parent_thread,
  count() AS runs,
${runColumns(scope, now)}
FROM runs
WHERE has(sessions.key, 'agent_session')
  AND function_slug NOT LIKE '%-thread'${
    filters.agent ? `\n  AND function_slug = ${quote(filters.agent)}` : ''
  }
  AND ${startedByAgent()}
GROUP BY thread${havingSql(having)}`;
}

// The rows a list is made of.
export function listed(
  scope: ThreadsScope,
  filters: ThreadFilters,
  withStatus: boolean,
  now: number
): string {
  // Cloud cannot read a run's second session here, so it keeps top-level threads.
  if (!filters.includeAsked || scope.cloud) return grouped(scope, filters, withStatus, now);
  if (filters.startedBy === 'agent') return groupedAsked(scope, filters, withStatus, now);
  const top = grouped(scope, filters, withStatus, now, "\n  '' AS parent_thread,");
  if (filters.startedBy === 'events') return top;
  return `${top}
UNION ALL${groupedAsked(scope, filters, withStatus, now)}`;
}

// How many threads each agent's own page lists, so the agents list agrees.
export function agentThreadsSql(scope: ThreadsScope, time: string, now: number = Date.now()) {
  const filters = { ...defaultThreadFilters, time, includeAsked: true };
  return `
SELECT lead_agent, count() AS threads
FROM (${listed(scope, filters, false, now)}
)
GROUP BY lead_agent
`;
}

export function threadsSql(
  scope: ThreadsScope,
  filters: ThreadFilters,
  sort: ThreadSort,
  now: number = Date.now(),
  limit: number = threadsLimit
): string {
  const order = `ORDER BY ${sortColumns[sort.id]} ${sort.desc ? 'DESC' : 'ASC'}, thread
LIMIT ${limit}
`;
  const rows = listed(scope, filters, true, now);
  // A union is ordered from outside it.
  return rows.includes('\nUNION ALL')
    ? `\nSELECT *\nFROM (${rows}\n)\n${order}`
    : `${rows}\n${order}`;
}

export type ThreadsRow = {
  thread: string;
  parent_thread?: string;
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

// Counts over every thread the time, agent and search filters match. The
// status filter only narrows `matching`, so the cards keep their breakdown.
export function threadTotalsSql(
  scope: ThreadsScope,
  filters: ThreadFilters,
  now: number = Date.now()
): string {
  const status = statusConditions[filters.status];
  return `
SELECT
  count() AS threads,
  countIf(${statusConditions.Running}) AS running,
  countIf(${statusConditions.Failed}) AS failed,
  ${status ? `countIf(${status})` : 'count()'} AS matching
FROM (${listed(scope, filters, false, now)}
)
`;
}

export type ThreadTotalsRow = {
  threads: number;
  running: number;
  failed: number;
  matching: number;
};

export type ThreadTotals = ThreadTotalsRow & {
  // Absent when no cost was recorded.
  cost_usd?: number;
};

// Tool steps have ids `agent:<turn>.<index>:<tool>`, model steps `agent:model:<n>`.
export function threadToolCallsSql(scope: ThreadsScope, threads: string[], asked = false): string {
  const ids = threads.map(quote).join(', ');
  const calls =
    "uniqExactIf(concat(s.run_id, extract(s.id, '^agent:([0-9]+\\.[0-9]+):')), s.id NOT LIKE 'agent:model:%') AS tool_calls";
  if (asked) {
    const { thread, from, inSession } = stepsFor(scope, true);
    return `
SELECT ${thread} AS thread, ${calls}
${from}
WHERE ${inSession} AND ${thread} IN (${ids}) AND s.id LIKE 'agent:%'
GROUP BY thread
`;
  }
  return scope.cloud
    ? `
SELECT sess.id AS thread, ${calls}
FROM step_attempts s JOIN runs r ON r.id = s.run_id ARRAY JOIN sessions AS sess
WHERE sess.key = 'agent_session' AND sess.id IN (${ids}) AND s.id LIKE 'agent:%'
GROUP BY thread
`
    : `
SELECT r.sessions.id[indexOf(r.sessions.key, 'agent_session')] AS thread, ${calls}
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE has(r.sessions.key, 'agent_session')
  AND r.sessions.id[indexOf(r.sessions.key, 'agent_session')] IN (${ids})
  AND s.id LIKE 'agent:%'
GROUP BY thread
`;
}

export type ThreadToolsRow = { thread: string; tool_calls: number };

function threadStatus(row: ThreadsRow): ThreadSummary['status'] {
  if (Number(row.open_runs) > 0) return 'Running';
  if (row.last_status === 'Failed' || row.last_status === 'Cancelled') return row.last_status;
  return 'Completed';
}

// The address of the agent that started a thread, which ends the thread's key.
export function askedBy(thread: string): string {
  const from = /:[0-9A-Z]{26}\.\d+\.[^.]+\.(.+)$/.exec(thread)?.[1];
  if (!from) return 'another agent';
  try {
    return decodeURIComponent(from);
  } catch {
    return from;
  }
}

export function toThreadSummaries(
  rows: ThreadsRow[],
  tools: ThreadToolsRow[],
  costs: ThreadCostRow[] = []
): (ThreadSummary & { costUsd?: number })[] {
  const costUsd = new Map(costs.map((c) => [c.thread, Number(c.cost_usd) || undefined]));
  const toolCalls = new Map(tools.map((t) => [t.thread, Number(t.tool_calls)]));
  return rows.map((row) => ({
    thread: row.thread,
    status: threadStatus(row),
    app: row.app,
    leadAgent: row.lead_agent,
    ...(row.parent_thread && {
      parentThread: row.parent_thread,
      askedBy: askedBy(row.thread),
    }),
    runs: Number(row.runs),
    failedRuns: Number(row.failed_runs),
    toolCalls: toolCalls.get(row.thread) ?? 0,
    runMs: Number(row.run_ms ?? 0),
    startedAt: row.first_queued_at,
    lastActivityAt: row.last_activity_at,
    costUsd: costUsd.get(row.thread),
  }));
}

export function toThreadTotals(
  row: ThreadTotalsRow | undefined,
  costUsd?: number | null
): ThreadTotals {
  return {
    ...(Number(costUsd) > 0 && { cost_usd: Number(costUsd) }),
    threads: Number(row?.threads ?? 0),
    running: Number(row?.running ?? 0),
    failed: Number(row?.failed ?? 0),
    matching: Number(row?.matching ?? 0),
  };
}

// The list's state as URL search params, so a filtered view survives a
// refresh, the back button and being shared.
export type ThreadSearch = {
  time?: string;
  status?: string;
  agent?: string;
  q?: string;
  tool?: string;
  by?: string;
  sort?: string;
  dir?: string;
};

export function validateThreadSearch(search: Record<string, unknown>): ThreadSearch {
  const text = (value: unknown) => (typeof value === 'string' && value ? value : undefined);
  return {
    time: text(search.time),
    status: text(search.status),
    agent: text(search.agent),
    // A link typed by hand carries an all-digit ID as a number.
    q: text(typeof search.q === 'number' ? String(search.q) : search.q),
    tool: text(search.tool),
    by: text(search.by),
    sort: text(search.sort),
    dir: text(search.dir),
  };
}

export function fromThreadSearch(search: ThreadSearch): {
  filters: ThreadFilters;
  sort: ThreadSort;
} {
  const id = search.sort && search.sort in sortColumns ? (search.sort as ThreadSort['id']) : null;
  return {
    filters: {
      time: timeFromSearch(search.time),
      status: search.status && search.status in statusConditions ? search.status : '',
      agent: search.agent ?? '',
      search: search.q ?? '',
      ...(search.tool && { tool: search.tool }),
      ...((search.by === 'events' || search.by === 'agent') && { startedBy: search.by }),
    },
    sort: id ? { id, desc: search.dir !== 'asc' } : defaultThreadSort,
  };
}

export function toThreadSearch(filters: ThreadFilters, sort: ThreadSort): ThreadSearch {
  const isDefault = sort.id === defaultThreadSort.id && sort.desc === defaultThreadSort.desc;
  return {
    time: timeToSearch(filters.time),
    status: filters.status || undefined,
    agent: filters.agent || undefined,
    q: filters.search || undefined,
    tool: filters.tool || undefined,
    by: filters.startedBy || undefined,
    sort: isDefault ? undefined : sort.id,
    dir: isDefault || sort.desc ? undefined : 'asc',
  };
}
