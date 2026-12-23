import {
  devServerThreadsScope,
  threadCostSql,
  totalCostSql,
  type ThreadCostRow,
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
      const [rows, totals, totalCost] = await Promise.all([
        queryInsights<ThreadsRow>(threadsSql(scope, filters, sort, now)),
        queryInsights<ThreadTotalsRow>(threadTotalsSql(scope, filters, now)),
        // Cost reads step output as JSON; the list stands without it.
        queryInsights<{ cost_usd: number }>(
          totalCostSql(scope, filters, now),
        ).catch(() => []),
      ]);
      const keys = rows.map((row) => row.thread);
      const [tools, costs] =
        keys.length > 0
          ? await Promise.all([
              queryInsights<ThreadToolsRow>(threadToolCallsSql(scope, keys)),
              queryInsights<ThreadCostRow>(threadCostSql(scope, keys)).catch(
                () => [],
              ),
            ])
          : [[], []];
      return {
        threads: toThreadSummaries(rows, tools, costs),
        totals: toThreadTotals(totals[0], totalCost[0]?.cost_usd),
      };
    },
    placeholderData: keepPreviousData,
    refetchInterval: 2000,
    retry: false,
  });
}
