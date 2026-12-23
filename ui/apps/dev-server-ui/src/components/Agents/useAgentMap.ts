import type { AgentMapData } from '@inngest/components/Agents/agentMapTypes';
import { keepPreviousData, useQuery } from '@tanstack/react-query';

import { agentMapSql, toAgentMap, type AgentMapRow } from './agentMapQuery';
import { queryInsights } from './insights';

// Whom the agent asked and what it called in the window, for `AgentMap`.
export function useAgentMap(
  { functionSlug, name }: { functionSlug: string; name: string },
  time = '',
) {
  return useQuery({
    // One read covers every agent, so it is shared between their pages.
    queryKey: ['agents', 'map', time],
    queryFn: () => queryInsights<AgentMapRow>(agentMapSql(time)),
    select: (rows): AgentMapData =>
      toAgentMap(rows, { functionSlug, name }, time),
    placeholderData: keepPreviousData,
    refetchInterval: 5000,
    retry: false,
  });
}
