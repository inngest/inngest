import {
  cloudThreadsScope,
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
import { useQuery } from '@tanstack/react-query';

import { useEnvironment } from '@/components/Environments/environment-context';
import { useQueryInsights } from './insights';
import { keepWithinEnv } from './keepWithinEnv';

export function useThreads(filters: ThreadFilters, sort: ThreadSort) {
  const envID = useEnvironment().id;
  const queryInsights = useQueryInsights();

  return useQuery({
    queryKey: ['agents', 'threads', envID, filters, sort],
    queryFn: async (): Promise<{
      threads: ThreadSummary[];
      totals: ThreadTotals;
    }> => {
      const now = Date.now();
      const scope = cloudThreadsScope;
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
    placeholderData: keepWithinEnv(envID),
    refetchInterval: 5000,
    retry: false,
  });
}
