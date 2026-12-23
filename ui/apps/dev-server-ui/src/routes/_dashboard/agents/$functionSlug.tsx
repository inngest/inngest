import { useMemo } from 'react';
import {
  AgentConfiguration,
  type AgentTab,
} from '@inngest/components/Agents/AgentConfiguration';
import { ThreadsTable } from '@inngest/components/Agents/ThreadsTable';
import { shortThreadKey } from '@inngest/components/Agents/threadShared';
import {
  fromThreadSearch,
  toThreadSearch,
  validateThreadSearch,
  type ThreadFilters,
  type ThreadSort,
} from '@inngest/components/Agents/threadsQuery';
import { ErrorCard } from '@inngest/components/Error/ErrorCard';
import { Header } from '@inngest/components/Header/Header';
import {
  ClientOnly,
  createFileRoute,
  useNavigate,
} from '@tanstack/react-router';

import { useAgents } from '@/components/Agents/useAgents';
import {
  shortError,
  useScrollMemory,
  useThreads,
} from '@/components/Agents/useThreads';
import { InsightsGuard } from '@/components/InsightsGuard';
import { pathCreator } from '@/utils/pathCreator';

type AgentSearch = Partial<ReturnType<typeof validateThreadSearch>> & {
  tab?: 'threads';
};

export const Route = createFileRoute('/_dashboard/agents/$functionSlug')({
  component: AgentPage,
  validateSearch: (search: Record<string, unknown>): AgentSearch => ({
    ...validateThreadSearch(search),
    agent: undefined,
    tab: search.tab === 'threads' ? 'threads' : undefined,
  }),
});

function AgentThreads({
  functionSlug,
  tools,
}: {
  functionSlug: string;
  tools: string[];
}) {
  const search = Route.useSearch();
  const navigate = useNavigate();
  const { filters, sort } = useMemo(() => fromThreadSearch(search), [search]);
  const scoped = useMemo(
    () => ({ ...filters, agent: functionSlug, includeAsked: true }),
    [filters, functionSlug],
  );
  const { data, error, isPending, refetch } = useThreads(scoped, sort);
  const update = (nextFilters: ThreadFilters, nextSort: ThreadSort) =>
    navigate({
      to: '/agents/$functionSlug',
      params: { functionSlug },
      search: {
        ...toThreadSearch(nextFilters, nextSort),
        agent: undefined,
        tab: 'threads',
      },
      replace: true,
      resetScroll: false,
    });

  if (error && !data)
    return <ErrorCard error={shortError(error)} reset={() => refetch()} />;
  return (
    <ThreadsTable
      threads={data?.threads ?? []}
      totals={data?.totals}
      filters={filters}
      onFiltersChange={(next) => update(next, sort)}
      sort={sort}
      onSortChange={(next) => update(filters, next)}
      agents={[]}
      tools={tools}
      hideStats
      hideAgent
      showStartedBy
      embedded
      isLoading={isPending}
      getThreadHref={({ thread }) => pathCreator.thread({ thread })}
      onOpen={({ thread }) =>
        navigate({ to: '/threads/$thread', params: { thread } })
      }
    />
  );
}

function AgentPage() {
  const scroller = useScrollMemory();
  const { functionSlug } = Route.useParams();
  const { tab = 'configuration', time } = Route.useSearch();
  const navigate = useNavigate();
  const { data, error, isPending, refetch } = useAgents();
  const agent = data?.find((a) => a.slug === functionSlug);

  const setTab = (next: AgentTab) =>
    navigate({
      to: '/agents/$functionSlug',
      params: { functionSlug },
      search: {
        tab: next === 'threads' ? 'threads' : undefined,
        time,
      },
      resetScroll: false,
    });

  return (
    <>
      <Header
        breadcrumb={[
          { text: 'Agents', href: pathCreator.agents() },
          {
            text: shortThreadKey(
              agent?.name ?? (isPending ? '...' : functionSlug),
            ),
          },
        ]}
        loading={isPending}
      />
      <ClientOnly>
        <div ref={scroller} className="bg-canvasBase flex-1 overflow-y-auto">
          {error && !data ? (
            <ErrorCard error={shortError(error)} reset={() => refetch()} />
          ) : isPending ? null : agent ? (
            <AgentConfiguration
              agent={agent}
              functionHref={pathCreator.function({ functionSlug })}
              threadsHref={pathCreator.threads({ agent: functionSlug })}
              appHref={agent.appID ? `/apps/app?id=${agent.appID}` : undefined}
              tab={tab}
              onTabChange={setTab}
              threads={
                <InsightsGuard>
                  <AgentThreads
                    functionSlug={functionSlug}
                    tools={agent.tools.map((tool) => tool.name)}
                  />
                </InsightsGuard>
              }
            />
          ) : (
            <div className="text-muted p-6 text-sm">Agent not found.</div>
          )}
        </div>
      </ClientOnly>
    </>
  );
}
