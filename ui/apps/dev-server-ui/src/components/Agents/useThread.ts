import { useMemo } from 'react';
import {
  createThreadReader,
  pageSize,
  stepsAfterSql,
} from '@inngest/components/Agents/threadReader';
import type {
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

function threadReader(key: string) {
  return createThreadReader(key, {
    runs: () =>
      queryInsights<ThreadRunRow>(`
        SELECT id, function_slug, app_name, status, queued_at, started_at,
          ended_at, error,
          sessions.id[indexOf(sessions.key, 'agent_thread')] AS thread_key
        FROM runs
        WHERE ${threadRuns(key)}
        ORDER BY queued_at
        LIMIT ${pageSize}
      `),
    steps: (runIds, after) =>
      queryInsights<ThreadStepRow>(`
        SELECT run_id, id, name, type, attempt, status, started_at, ended_at,
          output, error
        FROM step_attempts
        WHERE run_id IN (${runIds.map(sqlString).join(', ')})
          ${stepsAfterSql(after, sqlString)}
        ORDER BY ended_at, run_id, id, attempt
        LIMIT ${pageSize}
      `),
  });
}

export function useThread(key: string) {
  const read = useMemo(() => threadReader(key), [key]);

  return useQuery({
    queryKey: ['agents', 'thread', key],
    queryFn: () => read(),
    // The reader returns the same thread when nothing moved, so there is no
    // need to compare thousands of steps on every read.
    structuralSharing: false,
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
