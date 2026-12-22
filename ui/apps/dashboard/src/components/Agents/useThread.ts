import { useMemo } from 'react';
import {
  cloudScope,
  threadRunsSql,
  threadStepsSql,
} from '@inngest/components/Agents/sql';
import { createThreadReader } from '@inngest/components/Agents/threadReader';
import type {
  ThreadRunRow,
  ThreadStepRow,
} from '@inngest/components/Agents/threadTypes';
import { useQuery } from '@tanstack/react-query';

import { useEnvironment } from '@/components/Environments/environment-context';
import { useQueryInsights } from './insights';

export function useThread(key: string) {
  const envID = useEnvironment().id;
  const queryInsights = useQueryInsights();
  const read = useMemo(
    () =>
      createThreadReader(key, {
        runs: () => queryInsights<ThreadRunRow>(threadRunsSql(key, cloudScope)),
        steps: (runIds, after) =>
          queryInsights<ThreadStepRow>(
            threadStepsSql(runIds, after, cloudScope),
          ),
      }),
    [key, queryInsights],
  );

  return useQuery({
    queryKey: ['agents', 'thread', envID, key],
    queryFn: () => read(),
    // The reader returns the same thread when nothing moved, so there is no
    // need to compare thousands of steps on every read.
    structuralSharing: false,
    refetchInterval: (query) =>
      query.state.data?.status === 'RUNNING' ? 2000 : 5000,
    retry: false,
  });
}
