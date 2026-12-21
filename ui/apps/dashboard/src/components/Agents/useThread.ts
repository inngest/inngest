import { buildThread } from '@inngest/components/Agents/buildThread';
import {
  cloudScope,
  threadRunsSql,
  threadStepsSql,
} from '@inngest/components/Agents/sql';
import type {
  Thread,
  ThreadRunRow,
  ThreadStepRow,
} from '@inngest/components/Agents/threadTypes';
import { useQuery } from '@tanstack/react-query';

import { useEnvironment } from '@/components/Environments/environment-context';
import { useQueryInsights } from './insights';

export function useThread(key: string) {
  const envID = useEnvironment().id;
  const queryInsights = useQueryInsights();

  return useQuery({
    queryKey: ['agents', 'thread', envID, key],
    queryFn: async (): Promise<Thread | null> => {
      const [runs, steps] = await Promise.all([
        queryInsights<ThreadRunRow>(threadRunsSql(key, cloudScope)),
        queryInsights<ThreadStepRow>(threadStepsSql(key, cloudScope)),
      ]);
      return runs.length > 0 ? buildThread(key, runs, steps) : null;
    },
    refetchInterval: (query) =>
      query.state.data?.status === 'RUNNING' ? 2000 : 5000,
    retry: false,
  });
}
