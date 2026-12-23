import type {
  AgentMapData,
  MapAgent,
  MapHelper,
} from '@inngest/components/Agents/agentMapTypes';
import {
  sinceSql,
  timeToSearch,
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
// A run of a thread another agent started: the thread key names the run's own
// function, and ends with who asked, its slash encoded.
const asked = `(${thread} != ${session} AND replaceOne(splitByChar(':', ${thread})[1], '/', '-') = function_slug)`;
const caller = `if(${asked}, replaceOne(replaceAll(arrayElement(splitByChar('.', ${thread}), -1), '%2F', '/'), '/', '-'), '')`;
const name = `substring(function_slug, length(app_name) + 2)`;

// Every agent's part of the map over the window, in one read:
// - `agent`: its threads, failed ones being those whose latest run failed
// - `edge`: the runs one agent asked of another
// - `tool`: tool calls, counted once however often they were tried
export function agentMapSql(time: string, now: number = Date.now()): string {
  const start = sinceSql(time, now);
  const since = (column: string) => (start ? ` AND ${column} >= ${start}` : '');
  const runs = `FROM runs
WHERE has(sessions.key, 'agent_session') AND function_slug NOT LIKE '%-thread'${since(
    'queued_at',
  )}`;
  return `
SELECT 'agent' AS kind, '' AS caller, agent, any(short) AS name, count() AS n,
  countIf(latest = 'Failed') AS failed, countIf(open > 0) AS running
FROM (
  SELECT function_slug AS agent, ${session} AS root, any(${name}) AS short,
    argMax(status, queued_at) AS latest, countIf(ended_at IS NULL) AS open
  ${runs}
  GROUP BY agent, root
)
GROUP BY agent
UNION ALL
SELECT 'edge', ${caller} AS asker, function_slug AS agent, any(${name}), count(),
  countIf(status = 'Failed'), countIf(ended_at IS NULL)
${runs} AND ${asked}
GROUP BY asker, agent
UNION ALL
SELECT 'tool', r.asker, r.agent, c.tool, count(),
  countIf(c.status = 'Failed' OR c.tool_error),
  countIf(c.status NOT IN ('Completed', 'Failed', 'Cancelled') AND r.open)
FROM (
  SELECT run_id, extract(id, '^agent:[0-9]+\\\\.[0-9]+:([^:]+)') AS tool,
    extract(id, '^agent:([0-9]+\\\\.[0-9]+):') AS call,
    argMax(status, (attempt, ended_at)) AS status,
    argMax(startsWith(toString(output), '{"~error"'), (attempt, ended_at)) AS tool_error
  FROM step_attempts
  WHERE id LIKE 'agent:%' AND id NOT LIKE 'agent:model:%'${since(
    'run_queued_at',
  )}
  GROUP BY run_id, tool, call
) c
JOIN (
  SELECT id, function_slug AS agent, ${caller} AS asker, ended_at IS NULL AS open
  ${runs}
) r ON r.id = c.run_id
WHERE c.tool NOT IN ('', 'start_agent', 'message_agent')
GROUP BY r.asker, r.agent, c.tool
`;
}

// The map of `root` and, stepping into them, of everyone it asked.
export function toAgentMap(
  rows: AgentMapRow[],
  root: { functionSlug: string; name: string },
  time: string,
): AgentMapData {
  const edges = rows.filter((row) => row.kind === 'edge');
  const window = timeToSearch(time);
  const page = (slug: string, search: Record<string, string> = {}) => {
    const query = new URLSearchParams(search).toString();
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
      name: own?.name ?? root.name,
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
          href: page(slug, {
            tab: 'threads',
            tool,
            ...(window && { time: window }),
          }),
        })),
      href: page(slug),
      threadsHref: page(slug, {
        tab: 'threads',
        ...(window && { time: window }),
      }),
    };
  }
  // Over many calls a failure or two is usual.
  return { root: root.functionSlug, agents, hotRate: 0.02 };
}
