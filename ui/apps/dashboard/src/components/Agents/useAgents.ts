import {
  agentStatsSql,
  agentStepsSql,
  cloudScope,
  type AgentStatsRow,
  type AgentStepsRow,
} from '@inngest/components/Agents/sql';
import type {
  AgentStats,
  AgentSummary,
} from '@inngest/components/Agents/agentTypes';
import { useQuery } from '@tanstack/react-query';

import { useEnvironment } from '@/components/Environments/environment-context';
import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';
import { useQueryInsights } from './insights';
import { fetchRestAgents } from './restAgents';

const emptyStats: AgentStats = {
  threads: 0,
  runs: 0,
  failedRuns: 0,
  toolCalls: 0,
  avgModelMs: null,
  lastActivityAt: null,
};

// Agents come from function metadata (`GET /v2/functions?metadataType=agent`)
// so one with no runs still appears. Insights only adds the run stats.
export function useAgents() {
  const env = useEnvironment();
  const apiFetch = useInngestAPIFetch(env.slug);
  const queryInsights = useQueryInsights();

  return useQuery({
    queryKey: ['agents', 'list', env.id],
    queryFn: async ({ signal }): Promise<AgentSummary[]> => {
      const [agents, stats, steps] = await Promise.all([
        fetchRestAgents(apiFetch, signal),
        queryInsights<AgentStatsRow>(agentStatsSql(cloudScope)),
        queryInsights<AgentStepsRow>(agentStepsSql(cloudScope)),
      ]);
      const stepsBySlug = new Map(steps.map((row) => [row.fn, row]));
      const statsBySlug = new Map<string, AgentStats>(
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
      return agents.map((agent) => ({
        ...agent,
        ...(statsBySlug.get(agent.slug) ?? emptyStats),
      }));
    },
    refetchInterval: 10000,
    retry: false,
  });
}
