import {
  devServerThreadsScope,
  threadToolCallsSql,
  threadTotalsSql,
  threadsSql,
  toThreadSummaries,
  toThreadTotals,
  type ThreadFilters,
  type ThreadSort,
  type ThreadToolsRow,
  type ThreadTotals,
  type ThreadTotalsRow,
  type ThreadsRow,
} from '@inngest/components/Agents/threadsQuery';
import type { ThreadSummary } from '@inngest/components/Agents/types';
import { keepPreviousData, useQuery } from '@tanstack/react-query';

import { queryInsights } from './insights';

export function useThreads(filters: ThreadFilters, sort: ThreadSort) {
  return useQuery({
    queryKey: ['agents', 'threads', filters, sort],
    queryFn: async (): Promise<{
      threads: ThreadSummary[];
      totals: ThreadTotals;
    }> => {
      const now = Date.now();
      const scope = devServerThreadsScope;
      const [rows, totals] = await Promise.all([
        queryInsights<ThreadsRow>(threadsSql(scope, filters, sort, now)),
        queryInsights<ThreadTotalsRow>(threadTotalsSql(scope, filters, now)),
      ]);
      const tools =
        rows.length > 0
          ? await queryInsights<ThreadToolsRow>(
              threadToolCallsSql(
                scope,
                rows.map((row) => row.thread),
              ),
            )
          : [];
      return {
        threads: toThreadSummaries(rows, tools),
        totals: toThreadTotals(totals[0]),
      };
    },
    placeholderData: keepPreviousData,
    refetchInterval: 2000,
    retry: false,
  });
}
