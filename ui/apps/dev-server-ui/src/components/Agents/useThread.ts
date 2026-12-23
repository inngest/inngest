import { useMemo } from 'react';
import {
  createThreadReader,
  pageSize,
  parentThread,
  runsOfThread,
  stepsAfterSql,
} from '@inngest/components/Agents/threadReader';
import type {
  ThreadRunRow,
  ThreadStepRow,
} from '@inngest/components/Agents/threadTypes';
import { useQuery } from '@tanstack/react-query';

import { queryInsights, sqlString } from './insights';

const session = `sessions.id[indexOf(sessions.key, 'agent_session')]`;
const thread = `sessions.id[indexOf(sessions.key, 'agent_thread')]`;

// Every agent run of the conversation the thread is part of: its own, and
// those of the agents it started. A started agent's thread shares the session
// of the conversation it came from.
function threadRuns(key: string): string {
  return `${session} IN (
      SELECT ${session} FROM runs
      WHERE ${session} = ${sqlString(key)} OR ${thread} = ${sqlString(key)}
    ) AND function_slug NOT LIKE '%-thread'`;
}

function threadReader(key: string) {
  let parent: string | undefined;
  return createThreadReader(key, {
    parent: () => parent,
    runs: async () => {
      const rows = await queryInsights<ThreadRunRow & { root: string }>(`
        SELECT id, function_slug, app_name, status, queued_at, started_at,
          ended_at, error,
          ${thread} AS thread_key, ${session} AS root
        FROM runs
        WHERE ${threadRuns(key)}
        ORDER BY queued_at
        LIMIT ${pageSize}
      `);
      const root = rows[0]?.root;
      parent = parentThread(key, root, rows);
      return runsOfThread(key, root, rows);
    },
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
