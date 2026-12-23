import { useCallback, useMemo } from 'react';
import { ThreadsTable } from '@inngest/components/Agents/ThreadsTable';
import {
  fromThreadSearch,
  toThreadSearch,
  validateThreadSearch,
  type ThreadFilters,
  type ThreadSort,
} from '@inngest/components/Agents/threadsQuery';
import { Header } from '@inngest/components/Header/Header';
import {
  ClientOnly,
  createFileRoute,
  useNavigate,
} from '@tanstack/react-router';

import { useAgents } from '@/components/Agents/useAgents';
import { useLoadError } from '@/components/Agents/useLoadError';
import { useScrollMemory, useThreads } from '@/components/Agents/useThreads';
import { pathCreator } from '@/utils/pathCreator';

export const Route = createFileRoute('/_dashboard/threads/')({
  component: ThreadsPage,
  validateSearch: validateThreadSearch,
});

function ThreadsPage() {
  const scroller = useScrollMemory();
  const search = Route.useSearch();
  const { filters, sort } = useMemo(() => fromThreadSearch(search), [search]);
  const query = useThreads(filters, sort);
  const { data, isPending } = query;
  const loadError = useLoadError(query);
  const agentsQuery = useAgents();
  const agents = agentsQuery.data;
  // A stand-in from another list counts only that list's time range.
  const agentsLoading = agentsQuery.isLoading || agentsQuery.isPlaceholderData;
  const agentOptions = useMemo(
    () =>
      (agents ?? [])
        .map((agent) => ({ value: agent.slug, label: agent.name }))
        .sort((a, b) => a.label.localeCompare(b.label)),
    [agents],
  );
  const toolOptions = useMemo(
    () =>
      [
        ...new Set(
          (agents ?? []).flatMap((a) => a.tools.map((tool) => tool.name)),
        ),
      ].sort(),
    [agents],
  );
  const navigate = useNavigate();
  const update = useCallback(
    (nextFilters: ThreadFilters, nextSort: ThreadSort) =>
      navigate({
        to: '/threads',
        search: toThreadSearch(nextFilters, nextSort),
        replace: true,
      }),
    [navigate],
  );
  const setFilters = useCallback(
    (next: ThreadFilters) => update(next, sort),
    [update, sort],
  );

  return (
    <>
      <Header breadcrumb={[{ text: 'Threads' }]} />
      <ClientOnly>
        <div ref={scroller} className="bg-canvasBase flex-1 overflow-y-auto">
          <ThreadsTable
            threads={data?.threads ?? []}
            view={data?.view}
            totals={loadError ? undefined : data?.totals}
            loadError={loadError}
            filters={filters}
            onFiltersChange={setFilters}
            sort={sort}
            onSortChange={(next) => update(filters, next)}
            agents={agentOptions}
            tools={toolOptions}
            toolsLoading={agentsQuery.isLoading}
            setup={
              !agentsLoading && agents?.every((agent) => agent.threads === 0)
                ? {
                    hasAgents: agents.length > 0,
                    href: pathCreator.agents(),
                    onOpen: () => navigate({ to: '/agents' }),
                  }
                : undefined
            }
            // Whether an empty list is a new environment waits on the agents.
            isLoading={
              isPending || (agentsLoading && data?.threads.length === 0)
            }
            getThreadHref={({ thread }) => pathCreator.thread({ thread })}
            onOpen={({ thread }) =>
              navigate({ to: '/threads/$thread', params: { thread } })
            }
          />
        </div>
      </ClientOnly>
    </>
  );
}
