import {
  AgentsTable,
  type AgentFilters,
} from '@inngest/components/Agents/AgentsTable';
import {
  fromThreadSearch,
  timeToSearch,
  validateThreadSearch,
} from '@inngest/components/Agents/threadsQuery';
import { Header } from '@inngest/components/Header/Header';
import {
  ClientOnly,
  createFileRoute,
  useNavigate,
} from '@tanstack/react-router';
import { useCallback, useMemo } from 'react';

import { useAgents, useThreadTotals } from '@/components/Agents/useAgents';
import { useLoadError } from '@/components/Agents/useLoadError';
import { useScrollMemory } from '@/components/Agents/useThreads';
import { pathCreator } from '@/utils/pathCreator';

type AgentsSearch = { time?: string; q?: string; tool?: string };

export const Route = createFileRoute('/_dashboard/agents/')({
  component: AgentsPage,
  validateSearch: (search: Record<string, unknown>): AgentsSearch => {
    const { time, q, tool } = validateThreadSearch(search);
    return { time, q, tool };
  },
});

function AgentsPage() {
  const scroller = useScrollMemory();
  const search = Route.useSearch();
  const filters = useMemo(() => {
    const { time, search: q, tool = '' } = fromThreadSearch(search).filters;
    return { time, search: q, tool };
  }, [search]);
  const { time } = filters;
  const query = useAgents(time);
  const { data, isPending } = query;
  const loadError = useLoadError(query);
  const { data: threadTotals } = useThreadTotals(time);
  const navigate = useNavigate();
  const setFilters = useCallback(
    (next: AgentFilters) =>
      navigate({
        to: '/agents',
        search: {
          time: timeToSearch(next.time),
          q: next.search || undefined,
          tool: next.tool || undefined,
        },
        replace: true,
      }),
    [navigate],
  );

  return (
    <>
      <Header breadcrumb={[{ text: 'Agents' }]} />
      <ClientOnly>
        <div ref={scroller} className="bg-canvasBase flex-1 overflow-y-auto">
          <AgentsTable
            agents={data ?? []}
            isLoading={isPending}
            threadTotals={loadError ? undefined : threadTotals}
            loadError={loadError}
            onViewFailed={() =>
              navigate({
                to: '/threads',
                search: { time: timeToSearch(time), status: 'Failed' },
              })
            }
            filters={filters}
            onFiltersChange={setFilters}
            // The agent's page opens on the window its counts were read in.
            getAgentHref={({ slug }) => {
              const href = pathCreator.agent({ functionSlug: slug });
              const window = timeToSearch(time);
              return window ? `${href}?time=${window}` : href;
            }}
            onOpen={({ slug }) =>
              navigate({
                to: '/agents/$functionSlug',
                params: { functionSlug: slug },
                search: { time: timeToSearch(time) },
              })
            }
          />
        </div>
      </ClientOnly>
    </>
  );
}
