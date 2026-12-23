import type { AgentMapData } from '@inngest/components/Agents/agentMapTypes';
import type { ThreadFilters } from '@inngest/components/Agents/threadsQuery';
import { keepPreviousData, useQuery } from '@tanstack/react-query';

import { agentMapSql, toAgentMap, type AgentMapRow } from './agentMapQuery';
import { ifChanged } from './ifChanged';
import { queryInsights } from './insights';

// Whom the agent asked and what it called in the threads its page lists, for
// `AgentMap`. `filters.agent` is its function slug.
export function useAgentMap(
  filters: ThreadFilters,
  name: string,
  enabled: boolean,
) {
  return useQuery({
    queryKey: ['agents', 'map', filters],
    queryFn: (context) =>
      ifChanged(context, async () =>
        (
          await Promise.all(
            agentMapSql(filters).map((sql) => queryInsights<AgentMapRow>(sql)),
          )
        ).flat(),
      ),
    select: (rows): AgentMapData =>
      toAgentMap(rows, { functionSlug: filters.agent, name }, filters),
    // Another filter keeps the last answer up. Another agent's does not.
    placeholderData: (previous, query) =>
      (query?.queryKey[2] as ThreadFilters | undefined)?.agent === filters.agent
        ? keepPreviousData(previous)
        : undefined,
    enabled,
    refetchInterval: 5000,
    retry: false,
  });
}
