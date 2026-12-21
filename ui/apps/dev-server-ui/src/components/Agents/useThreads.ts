import type { ThreadSummary } from '@inngest/components/Agents/types';
import { useQuery } from '@tanstack/react-query';

import { queryInsights } from './insights';

// One row per top-level thread: the runs of a thread and of every agent it
// started share the `agent_session` session.
// Aliases must not shadow a column another aggregate reads.
const threadsSql = `
SELECT
  sessions.id[indexOf(sessions.key, 'agent_session')] AS thread,
  count() AS runs,
  countIf(status = 'Failed') AS failed_runs,
  countIf(ended_at IS NULL) AS open_runs,
  argMax(status, queued_at) AS last_status,
  argMin(function_slug, queued_at) AS lead_agent,
  argMin(app_name, queued_at) AS app,
  sum(dateDiff('millisecond', started_at, ended_at)) AS run_ms,
  min(queued_at) AS first_queued_at,
  max(coalesce(ended_at, started_at, queued_at)) AS last_activity_at
FROM runs
WHERE has(sessions.key, 'agent_session') AND function_slug NOT LIKE '%-thread'
GROUP BY thread
ORDER BY last_activity_at DESC
LIMIT 200
`;

// Tool steps have ids `agent:<turn>.<index>:<tool>`, model steps `agent:model:<n>`.
const toolCallsSql = `
SELECT
  r.sessions.id[indexOf(r.sessions.key, 'agent_session')] AS thread,
  uniqExactIf(concat(s.run_id, extract(s.id, '^agent:([0-9]+\\.[0-9]+):')), s.id NOT LIKE 'agent:model:%') AS tool_calls
FROM step_attempts s JOIN runs r ON r.id = s.run_id
WHERE has(r.sessions.key, 'agent_session') AND s.id LIKE 'agent:%'
GROUP BY thread
`;

type ToolRow = { thread: string; tool_calls: number };

type Row = {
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

export function useThreads() {
  return useQuery({
    queryKey: ['agents', 'threads'],
    queryFn: async (): Promise<ThreadSummary[]> => {
      const [rows, tools] = await Promise.all([
        queryInsights<Row>(threadsSql),
        queryInsights<ToolRow>(toolCallsSql),
      ]);
      const toolCalls = new Map(
        tools.map((t) => [t.thread, Number(t.tool_calls)]),
      );
      return rows.map((row) => ({
        thread: row.thread,
        status:
          Number(row.open_runs) > 0
            ? 'Running'
            : row.last_status === 'Failed'
            ? 'Failed'
            : 'Completed',
        app: row.app,
        leadAgent: row.lead_agent,
        runs: Number(row.runs),
        failedRuns: Number(row.failed_runs),
        toolCalls: toolCalls.get(row.thread) ?? 0,
        runMs: Number(row.run_ms ?? 0),
        startedAt: row.first_queued_at,
        lastActivityAt: row.last_activity_at,
      }));
    },
    refetchInterval: 2000,
    retry: false,
  });
}
