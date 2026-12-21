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

const runLimit = 500;
const stepLimit = 5000;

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
          LIMIT ${runLimit}
        `),
        queryInsights<ThreadStepRow>(`
          SELECT run_id, id, name, type, attempt, status, started_at, ended_at,
            output, error
          FROM step_attempts
          WHERE run_id IN (SELECT id FROM runs WHERE ${threadRuns(key)})
          ORDER BY started_at, attempt
          LIMIT ${stepLimit}
        `),
      ]);
      if (runs.length === 0) return null;
      return {
        ...buildThread(key, runs, steps),
        truncated: runs.length >= runLimit || steps.length >= stepLimit,
      };
    },
    // A thread goes quiet for a moment between one agent finishing and the
    // next waking, so it is read quickly for a while after it last moved too.
    refetchInterval: (query) => {
      const thread = query.state.data;
      const active =
        thread?.status === 'RUNNING' ||
        (thread && Date.now() - thread.lastActivityAt < 20_000);
      return active ? 1000 : 5000;
    },
    retry: false,
  });
}
