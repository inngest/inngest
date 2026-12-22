import { useMemo } from 'react';
import { threadRunsSql, threadStepsSql } from '@inngest/components/Agents/sql';
import { createThreadReader } from '@inngest/components/Agents/threadReader';
import type {
  ThreadRunRow,
  ThreadStepRow,
} from '@inngest/components/Agents/threadTypes';
import { useQuery } from '@tanstack/react-query';

import { queryInsights } from './insights';

export function useThread(key: string) {
  const read = useMemo(
    () =>
      createThreadReader(key, {
        runs: () => queryInsights<ThreadRunRow>(threadRunsSql(key)),
        steps: (runIds, after) =>
          queryInsights<ThreadStepRow>(threadStepsSql(runIds, after)),
      }),
    [key],
  );

  return useQuery({
    queryKey: ['agents', 'thread', key],
    queryFn: () => read(),
    // The reader returns the same thread when nothing moved, so there is no
    // need to compare thousands of steps on every read.
    structuralSharing: false,
    refetchInterval: (query) =>
      query.state.data?.status === 'RUNNING' ? 1500 : 5000,
    retry: false,
  });
}
