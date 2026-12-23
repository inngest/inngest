import {
  overviewRows,
  type AgentOverviewData,
} from '@inngest/components/Agents/AgentOverview';
import {
  bucketStep,
  helpersSql,
  overviewCostSql,
  overviewCountsSql,
  overviewFirstSql,
  toBuckets,
  type OverviewCountRow,
} from '@inngest/components/Agents/overviewQuery';
import {
  defaultThreadSort,
  devServerThreadsScope as scope,
  threadsSql,
  toThreadSummaries,
  type ThreadFilters,
  type ThreadsRow,
} from '@inngest/components/Agents/threadsQuery';
import type { ThreadStatus } from '@inngest/components/Agents/types';
import { keepPreviousData, useQuery } from '@tanstack/react-query';

import { ifChanged } from './ifChanged';
import { queryInsights } from './insights';

const windowMs: Record<string, number> = {
  '1h': 3_600_000,
  '24h': 86_400_000,
  '7d': 604_800_000,
};

async function counts(filters: ThreadFilters, now: number) {
  let first = now - (windowMs[filters.time] ?? 0);
  if (!filters.time) {
    const rows = await queryInsights<{ first: string | null }>(
      overviewFirstSql(scope, filters, now),
    );
    // No threads reads as null or as the epoch.
    const at = new Date(rows[0]?.first ?? now).getTime();
    first = at > 0 ? at : now;
  }
  const step = bucketStep(filters.time, now - first);
  const rows = await queryInsights<OverviewCountRow>(
    overviewCountsSql(
      scope,
      filters,
      step,
      Intl.DateTimeFormat().resolvedOptions().timeZone,
      now,
    ),
  );
  const totals: Record<ThreadStatus, number> = {
    Completed: 0,
    Running: 0,
    Failed: 0,
    Cancelled: 0,
  };
  for (const row of rows) totals[row.status] += Number(row.threads);
  return {
    counts: totals,
    step,
    buckets: toBuckets(rows, filters.time, step, first, now),
  };
}

async function rows(filters: ThreadFilters, now: number) {
  const result = await queryInsights<ThreadsRow>(
    threadsSql(
      scope,
      { ...filters, includeAsked: true },
      defaultThreadSort,
      now,
      overviewRows,
    ),
  );
  return toThreadSummaries(result, []);
}

// `filters.agent` is the agent's function slug. Without `full` only the counts
// and the attention rows are read, for the header on the other tabs.
export function useAgentOverview(
  filters: ThreadFilters,
  // How other agents name this one.
  address: string | undefined,
  full: boolean,
  enabled: boolean,
) {
  return useQuery({
    queryKey: ['agents', 'overview', filters, address, full],
    queryFn: (context) =>
      ifChanged(context, async (): Promise<AgentOverviewData> => {
        const now = Date.now();
        // Attention follows a status filter that can match it.
        const attention =
          filters.status === ''
            ? 'Attention'
            : ['Attention', 'Failed', 'Cancelled'].includes(filters.status)
            ? filters.status
            : undefined;
        const [totals, recent, needy, cost, helpers] = await Promise.all([
          counts(filters, now),
          full ? rows(filters, now) : [],
          attention ? rows({ ...filters, status: attention }, now) : [],
          // Cost reads step output as JSON; the page stands without it.
          full
            ? queryInsights<{ cost_usd: number | null }>(
                overviewCostSql(scope, filters, now),
              ).catch(() => [])
            : [],
          full && address
            ? queryInsights<{ function_slug: string }>(
                helpersSql(address, filters.time, now),
              )
            : [],
        ]);
        return {
          ...totals,
          recent,
          attention: needy,
          helpers: helpers.map((row) => row.function_slug),
          costUsd: Number(cost[0]?.cost_usd) || undefined,
        };
      }),
    enabled,
    // Another filter keeps the last answer up. Another agent's does not, nor
    // do the header's bare counts stand in for the whole page.
    placeholderData: (previous, query) => {
      const [, , last, , wasFull] = query?.queryKey ?? [];
      return (last as ThreadFilters | undefined)?.agent === filters.agent &&
        (wasFull || !full)
        ? keepPreviousData(previous)
        : undefined;
    },
    refetchInterval: full ? 3000 : 5000,
    retry: false,
  });
}
