import { useMemo } from 'react';
import {
  agentStatsSql,
  agentStepsSql,
  cloudScope,
  type AgentStatsRow,
  type AgentStepsRow,
} from '@inngest/components/Agents/sql';
import type {
  AgentConfig,
  AgentStats,
  AgentSummary,
} from '@inngest/components/Agents/agentTypes';
import {
  cloudThreadsScope,
  defaultThreadFilters,
  threadTotalsSql,
  toThreadTotals,
  type ThreadTotals,
  type ThreadTotalsRow,
} from '@inngest/components/Agents/threadsQuery';
import { useQuery } from '@tanstack/react-query';

import { useEnvironment } from '@/components/Environments/environment-context';
import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';
import { useAccountFeatures } from '@/utils/useAccountFeatures';
import { useQueryInsights } from './insights';
import { keepWithinEnv } from './keepWithinEnv';
import { fetchRestAgents, fetchRouteTriggers } from './restAgents';

const emptyStats: AgentStats = {
  threads: 0,
  runs: 0,
  failedRuns: 0,
  toolCalls: 0,
  avgModelMs: null,
  lastActivityAt: null,
};

// Agents come from function metadata (`GET /v2/functions?metadataType=agent`)
// so one with no runs still appears. What an agent is changes only on a sync.
export function useAgentConfigs() {
  const env = useEnvironment();
  const apiFetch = useInngestAPIFetch(env.slug);

  return useQuery({
    queryKey: ['agents', 'configs', env.id],
    queryFn: ({ signal }) => fetchRestAgents(apiFetch, signal),
    refetchInterval: 30_000,
    retry: false,
  });
}

function useAgentStats(time: string) {
  const envID = useEnvironment().id;
  const queryInsights = useQueryInsights();
  // Last activity looks back as far as the account keeps runs, like the runs
  // view, and no further.
  const historyDays = useAccountFeatures().data?.history ?? 7;

  return useQuery({
    queryKey: ['agents', 'stats', envID, time, historyDays],
    queryFn: async (): Promise<Map<string, AgentStats>> => {
      const [stats, steps] = await Promise.all([
        queryInsights<AgentStatsRow>(
          agentStatsSql(cloudScope, time, Date.now(), historyDays),
        ),
        queryInsights<AgentStepsRow>(agentStepsSql(cloudScope, time)),
      ]);
      const stepsBySlug = new Map(steps.map((row) => [row.fn, row]));
      return new Map(
        stats.map((row) => {
          const step = stepsBySlug.get(row.function_slug);
          return [
            row.function_slug,
            {
              threads: Number(row.threads),
              runs: Number(row.runs),
              failedRuns: Number(row.failed_runs),
              toolCalls: Number(step?.tool_calls ?? 0),
              avgModelMs: step?.model_ms == null ? null : Number(step.model_ms),
              lastActivityAt: row.last_activity_at ?? null,
            },
          ];
        }),
      );
    },
    placeholderData: keepWithinEnv(envID),
    refetchInterval: 10_000,
    retry: false,
  });
}

// Every agent with its run stats. A page that only needs to know which agents
// there are uses `useAgentConfigs`, which leaves Insights alone.
export function useAgents(time = '') {
  const configs = useAgentConfigs();
  const stats = useAgentStats(time);
  const data = useMemo(
    (): AgentSummary[] | undefined =>
      configs.data &&
      stats.data &&
      configs.data.map((agent) => ({
        ...agent,
        ...(stats.data.get(agent.slug) ?? emptyStats),
      })),
    [configs.data, stats.data],
  );
  return {
    data,
    error: configs.error ?? stats.error,
    isPending: configs.isPending || stats.isPending,
    refetch: () => Promise.all([configs.refetch(), stats.refetch()]),
  };
}

// Counts over the top-level threads active in the window, as the threads
// list counts them.
export function useThreadTotals(time: string) {
  const envID = useEnvironment().id;
  const queryInsights = useQueryInsights();

  return useQuery({
    queryKey: ['agents', 'thread-totals', envID, time],
    queryFn: async (): Promise<ThreadTotals> => {
      const rows = await queryInsights<ThreadTotalsRow>(
        threadTotalsSql(cloudThreadsScope, { ...defaultThreadFilters, time }),
      );
      return toThreadTotals(rows[0]);
    },
    placeholderData: keepWithinEnv(envID),
    refetchInterval: 10_000,
    retry: false,
  });
}

// What starts an agent is on its route function, which the agents list does
// not return, so the agent page looks it up in the agent's app.
export function useAgentTriggers(agent: AgentConfig | undefined) {
  const env = useEnvironment();
  const apiFetch = useInngestAPIFetch(env.slug);

  return useQuery({
    queryKey: ['agents', 'triggers', env.id, agent?.slug],
    queryFn: ({ signal }) =>
      agent ? fetchRouteTriggers(apiFetch, agent, signal) : [],
    enabled: Boolean(agent),
    staleTime: 60_000,
    retry: false,
  });
}
