import type {
  AgentMapData,
  MapAgent,
  MapHelper,
} from '@inngest/components/Agents/agentMapTypes';
import {
  defaultThreadSort,
  devServerThreadsScope as scope,
  listed,
  startedByAgent,
  statusConditions,
  quote,
  toThreadSearch,
  type ThreadFilters,
} from '@inngest/components/Agents/threadsQuery';

export type AgentMapRow = {
  kind: 'agent' | 'edge' | 'tool';
  // The function that asked, when another agent did.
  caller: string;
  agent: string;
  // The agent's short name, or the tool's.
  name: string;
  n: number;
  failed: number;
  running: number;
};

const session = `sessions.id[indexOf(sessions.key, 'agent_session')]`;
const thread = `sessions.id[indexOf(sessions.key, 'agent_thread')]`;
// Who asked ends the thread's key, its slash encoded.
const caller = `if(${startedByAgent()}, replaceOne(replaceAll(arrayElement(splitByChar('.', ${thread}), -1), '%2F', '/'), '/', '-'), '')`;
const name = `substring(function_slug, length(app_name) + 2)`;
const agentRuns = `FROM runs
WHERE has(sessions.key, 'agent_session') AND function_slug NOT LIKE '%-thread'`;

// The map of `filters.agent` over the threads its page lists, each read on its own
// to stay within what Insights takes in one query:
// - `agent`: those threads, counted as the page's cards count them
// - `edge`: the runs in them one agent asked of another
// - `tool`: tool calls in them, counted once however often they were tried
export function agentMapSql(
  filters: ThreadFilters,
  now: number = Date.now(),
): string[] {
  const listedBy = (startedBy?: string) =>
    listed(
      scope,
      { ...filters, includeAsked: true, ...(startedBy && { startedBy }) },
      true,
      now,
    );
  const rows = listedBy();
  const keys = (startedBy: string) =>
    `(SELECT thread FROM (${listedBy(startedBy)}\n))`;
  // A top-level thread is its runs' session, which the agents they asked share.
  // A thread another agent started is its runs' own key, and those it asked
  // are found by the run their keys name.
  const members: string[] = [];
  if (filters.startedBy !== 'agent') {
    members.push(`${session} IN ${keys('events')}`);
  }
  if (filters.startedBy !== 'events') {
    const own = `${thread} IN ${keys('agent')}`;
    members.push(
      own,
      `extract(${thread}, ':([0-9A-Z]{26})\\\\.[0-9]+\\\\.') IN (SELECT id ${agentRuns} AND ${own})`,
    );
  }
  const runs = `${agentRuns}
  AND (${members.join('\n    OR ')})`;
  return [
    `
SELECT 'agent' AS kind, '' AS caller, ${quote(
      filters.agent,
    )} AS agent, '' AS name,
  count() AS n, countIf(${statusConditions.Failed}) AS failed,
  countIf(${statusConditions.Running}) AS running
FROM (${rows}
)
`,
    `
SELECT 'edge' AS kind, ${caller} AS caller, function_slug AS agent, any(${name}) AS name, count() AS n,
  countIf(status = 'Failed') AS failed, countIf(ended_at IS NULL) AS running
${runs} AND ${startedByAgent()}
GROUP BY caller, agent
`,
    `
SELECT 'tool' AS kind, r.asker AS caller, r.agent AS agent, c.tool AS name, count() AS n,
  countIf(c.status = 'Failed' OR c.tool_error) AS failed,
  countIf(c.status NOT IN ('Completed', 'Failed', 'Cancelled') AND r.open) AS running
FROM (
  SELECT run_id, extract(id, '^agent:[0-9]+\\\\.[0-9]+:([^:]+)') AS tool,
    extract(id, '^agent:([0-9]+\\\\.[0-9]+):') AS call,
    argMax(status, (attempt, ended_at)) AS status,
    argMax(startsWith(toString(output), '{"~error"'), (attempt, ended_at)) AS tool_error
  FROM step_attempts
  WHERE id LIKE 'agent:%' AND id NOT LIKE 'agent:model:%'
  GROUP BY run_id, tool, call
) c
JOIN (
  SELECT id, function_slug AS agent, ${caller} AS asker, ended_at IS NULL AS open
  ${runs}
) r ON r.id = c.run_id
WHERE c.tool NOT IN ('', 'start_agent', 'message_agent')
GROUP BY r.asker, r.agent, c.tool
`,
  ];
}

// The map of `root` and, stepping into them, of everyone it asked.
export function toAgentMap(
  rows: AgentMapRow[],
  root: { functionSlug: string; name: string },
  filters: ThreadFilters,
): AgentMapData {
  const edges = rows.filter((row) => row.kind === 'edge');
  // Only the time means the same on another agent's page.
  const search = toThreadSearch({ ...filters, agent: '' }, defaultThreadSort);
  const carried = (slug: string) =>
    slug === root.functionSlug ? search : { time: search.time };
  const page = (slug: string, search: object = {}) => {
    const query = new URLSearchParams(
      Object.entries(search).filter((entry): entry is [string, string] =>
        Boolean(entry[1]),
      ),
    ).toString();
    return `/agents/${encodeURIComponent(slug)}${query ? `?${query}` : ''}`;
  };
  const agents: Record<string, MapAgent> = {};
  const pending: Array<{ id: string; slug: string; edge?: AgentMapRow }> = [
    { id: root.functionSlug, slug: root.functionSlug },
  ];
  for (let next = pending.pop(); next; next = pending.pop()) {
    const { id, slug, edge } = next;
    if (agents[id]) continue;
    const helpers: MapHelper[] = edges
      .filter((row) => row.caller === slug)
      .sort((a, b) => b.n - a.n || a.name.localeCompare(b.name))
      .map((row) => {
        const helper = `${slug}>${row.agent}`;
        pending.push({ id: helper, slug: row.agent, edge: row });
        return {
          id: helper,
          name: row.name,
          calls: Number(row.n),
          failed: Number(row.failed),
          running: Number(row.running),
        };
      });
    // Stepped into, an agent shows what it did for whoever asked it.
    const tools = new Map<
      string,
      { calls: number; failed: number; running: number }
    >();
    for (const row of rows) {
      if (row.kind !== 'tool' || row.agent !== slug) continue;
      if (edge && row.caller !== edge.caller) continue;
      const tool = tools.get(row.name) ?? { calls: 0, failed: 0, running: 0 };
      tool.calls += Number(row.n);
      tool.failed += Number(row.failed);
      tool.running += Number(row.running);
      tools.set(row.name, tool);
    }
    const own =
      edge ?? rows.find((row) => row.kind === 'agent' && row.agent === slug);
    agents[id] = {
      name: edge?.name ?? root.name,
      count: Number(own?.n ?? 0),
      failed: Number(own?.failed ?? 0),
      running: Number(own?.running ?? 0),
      unit: edge ? 'calls' : 'threads',
      helpers,
      tools: [...tools]
        .sort(([a, x], [b, y]) => y.calls - x.calls || a.localeCompare(b))
        .map(([tool, counts]) => ({
          name: tool,
          ...counts,
          href: page(slug, { ...carried(slug), tab: 'threads', tool }),
        })),
      href: page(slug),
      threadsHref: page(slug, { ...carried(slug), tab: 'threads' }),
    };
  }
  // Over many calls a failure or two is usual.
  return { root: root.functionSlug, agents, hotRate: 0.02 };
}
