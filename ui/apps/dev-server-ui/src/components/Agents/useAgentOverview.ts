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
  defaultThreadFilters,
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

// Whether any thread in the time range needs attention, for the header pill,
// which the page's other filters leave alone.
export function useNeedsAttention(agent: string, time: string) {
  return useQuery({
    queryKey: ['agents', 'needs-attention', agent, time],
    queryFn: (context) =>
      ifChanged(context, async () => {
        const filters = { ...defaultThreadFilters, agent, time };
        const found = await rows(
          { ...filters, status: 'Attention' },
          Date.now(),
        );
        return found.length > 0;
      }),
    // Another time range keeps the pill up until it is read. Another agent's does not.
    placeholderData: (previous, query) =>
      query?.queryKey[2] === agent ? previous : undefined,
    refetchInterval: 3000,
    retry: false,
  });
}

async function helperSlugs(address: string, time: string, now: number) {
  const found = await queryInsights<{ function_slug: string }>(
    helpersSql(address, time, now),
  );
  return found.map((row) => row.function_slug);
}

// The overview's helpers alone, for the Configuration tab.
export function useHelpers(
  address: string | undefined,
  time: string,
  enabled: boolean,
) {
  return useQuery({
    queryKey: ['agents', 'helpers', address, time],
    queryFn: (context) =>
      ifChanged(context, () => helperSlugs(address ?? '', time, Date.now())),
    enabled: enabled && !!address,
    refetchInterval: 5000,
    retry: false,
  });
}

// `filters.agent` is the agent's function slug.
export function useAgentOverview(
  filters: ThreadFilters,
  // How other agents name this one.
  address: string | undefined,
  enabled: boolean,
) {
  return useQuery({
    queryKey: ['agents', 'overview', filters, address],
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
          rows(filters, now),
          attention ? rows({ ...filters, status: attention }, now) : [],
          // Cost reads step output as JSON; the page stands without it.
          queryInsights<{ cost_usd: number | null }>(
            overviewCostSql(scope, filters, now),
          ).catch(() => []),
          address ? helperSlugs(address, filters.time, now) : [],
        ]);
        return {
          view: JSON.stringify(filters),
          ...totals,
          recent,
          attention: needy,
          helpers,
          costUsd: Number(cost[0]?.cost_usd) || undefined,
        };
      }),
    enabled,
    // Another filter keeps the last answer up. Another agent's does not.
    placeholderData: (previous, query) =>
      (query?.queryKey[2] as ThreadFilters | undefined)?.agent === filters.agent
        ? keepPreviousData(previous)
        : undefined,
    refetchInterval: 3000,
    retry: false,
  });
}
