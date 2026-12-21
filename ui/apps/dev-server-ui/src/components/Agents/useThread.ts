import { buildThread } from '@inngest/components/Agents/buildThread';
import type {
  Thread,
  ThreadRunRow,
  ThreadStepRow,
} from '@inngest/components/Agents/threadTypes';
import { threadRunsSql, threadStepsSql } from '@inngest/components/Agents/sql';
import { useQuery } from '@tanstack/react-query';

import { queryInsights } from './insights';

export function useThread(key: string) {
  return useQuery({
    queryKey: ['agents', 'thread', key],
    queryFn: async (): Promise<Thread | null> => {
      const [runs, steps] = await Promise.all([
        queryInsights<ThreadRunRow>(threadRunsSql(key)),
        queryInsights<ThreadStepRow>(threadStepsSql(key)),
      ]);
      return runs.length > 0 ? buildThread(key, runs, steps) : null;
    },
    refetchInterval: (query) =>
      query.state.data?.status === 'RUNNING' ? 1500 : 5000,
    retry: false,
  });
}
