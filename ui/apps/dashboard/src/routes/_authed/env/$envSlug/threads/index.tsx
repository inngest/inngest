import { useCallback, useMemo } from 'react';
import { ThreadsTable } from '@inngest/components/Agents/ThreadsTable';
import {
  fromThreadSearch,
  toThreadSearch,
  validateThreadSearch,
  type ThreadFilters,
  type ThreadSort,
} from '@inngest/components/Agents/threadsQuery';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import { ClientOnly, createFileRoute } from '@tanstack/react-router';

import { useAgentConfigs } from '@/components/Agents/useAgents';
import { useThreads } from '@/components/Agents/useThreads';
import { pathCreator } from '@/utils/urls';

export const Route = createFileRoute('/_authed/env/$envSlug/threads/')({
  component: ThreadsPage,
  validateSearch: validateThreadSearch,
});

function ThreadsPage() {
  const { envSlug } = Route.useParams();
  const navigate = Route.useNavigate();
  const search = Route.useSearch();
  const { filters, sort } = useMemo(() => fromThreadSearch(search), [search]);
  const { data, error, isPending, refetch } = useThreads(filters, sort);
  const { data: agents } = useAgentConfigs();
  const agentOptions = useMemo(
    () =>
      (agents ?? [])
        .map((agent) => ({ value: agent.slug, label: agent.name }))
        .sort((a, b) => a.label.localeCompare(b.label)),
    [agents],
  );
  const update = useCallback(
    (nextFilters: ThreadFilters, nextSort: ThreadSort) =>
      navigate({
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
        <div className="bg-canvasBase flex-1 overflow-y-auto">
          {error ? (
            <ErrorCard error={error} reset={() => refetch()} />
          ) : (
            <ThreadsTable
              threads={data?.threads ?? []}
              totals={data?.totals}
              filters={filters}
              onFiltersChange={setFilters}
              sort={sort}
              onSortChange={(next) => update(filters, next)}
              agents={agentOptions}
              isLoading={isPending}
              getThreadHref={({ thread }) =>
                pathCreator.thread({ envSlug, thread })
              }
              onOpen={({ thread }) =>
                navigate({ to: pathCreator.thread({ envSlug, thread }) })
              }
            />
          )}
        </div>
      </ClientOnly>
    </>
  );
}
