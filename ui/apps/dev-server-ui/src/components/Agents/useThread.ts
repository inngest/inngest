import { buildThread } from '@inngest/components/Agents/buildThread';
import type {
  Thread,
  ThreadRunRow,
  ThreadStepRow,
} from '@inngest/components/Agents/threadTypes';
import { useQuery } from '@tanstack/react-query';

import { queryInsights, sqlString } from './insights';

// Every agent run in the thread, including the runs of agents it started.
function threadRuns(key: string): string {
  return `sessions.id[indexOf(sessions.key, 'agent_session')] = ${sqlString(
    key,
  )} AND function_slug NOT LIKE '%-thread'`;
}

export function useThread(key: string) {
  return useQuery({
    queryKey: ['agents', 'thread', key],
    queryFn: async (): Promise<Thread | null> => {
      const [runs, steps] = await Promise.all([
        queryInsights<ThreadRunRow>(`
          SELECT id, function_slug, app_name, status, queued_at, started_at,
            ended_at, error,
            sessions.id[indexOf(sessions.key, 'agent_thread')] AS thread_key
          FROM runs
          WHERE ${threadRuns(key)}
          ORDER BY queued_at
          LIMIT 500
        `),
        queryInsights<ThreadStepRow>(`
          SELECT run_id, id, name, type, attempt, status, started_at, ended_at,
            output, error
          FROM step_attempts
          WHERE run_id IN (SELECT id FROM runs WHERE ${threadRuns(key)})
          ORDER BY started_at, attempt
          LIMIT 5000
        `),
      ]);
      return runs.length > 0 ? buildThread(key, runs, steps) : null;
    },
    refetchInterval: (query) =>
      query.state.data?.status === 'RUNNING' ? 1500 : 5000,
    retry: false,
  });
}
