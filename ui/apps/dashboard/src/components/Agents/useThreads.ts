import {
  cloudScope,
  threadsSql,
  threadToolCallsSql,
  type ThreadsRow,
  type ThreadToolsRow,
} from '@inngest/components/Agents/sql';
import type { ThreadSummary } from '@inngest/components/Agents/types';
import { useQuery } from '@tanstack/react-query';

import { useEnvironment } from '@/components/Environments/environment-context';
import { useQueryInsights } from './insights';

export function useThreads() {
  const envID = useEnvironment().id;
  const queryInsights = useQueryInsights();

  return useQuery({
    queryKey: ['agents', 'threads', envID],
    queryFn: async (): Promise<ThreadSummary[]> => {
      const [rows, tools] = await Promise.all([
        queryInsights<ThreadsRow>(threadsSql(cloudScope)),
        queryInsights<ThreadToolsRow>(threadToolCallsSql(cloudScope)),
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
    refetchInterval: 5000,
    retry: false,
  });
}
