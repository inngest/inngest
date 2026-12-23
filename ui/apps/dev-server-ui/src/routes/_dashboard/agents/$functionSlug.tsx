import { useMemo } from 'react';
import {
  AgentConfiguration,
  type AgentTab,
} from '@inngest/components/Agents/AgentConfiguration';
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
import { useQuery } from '@tanstack/react-query';
import {
  ClientOnly,
  createFileRoute,
  useNavigate,
} from '@tanstack/react-router';

import { useAgents } from '@/components/Agents/useAgents';
import { useThreads } from '@/components/Agents/useThreads';
import { InsightsGuard } from '@/components/InsightsGuard';
import { client } from '@/store/baseApi';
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

// The app page is addressed by the app's UUID, which the agent list lacks.
function useAppID(functionSlug: string) {
  return useQuery({
    queryKey: ['agents', 'app-id', functionSlug],
    queryFn: async () => {
      const { functions } = await client.request<{
        functions: Array<{ slug: string; app: { id: string } | null }>;
      }>(`query AgentAppIDs { functions { slug app { id } } }`);
      return functions.find((fn) => fn.slug === functionSlug)?.app?.id ?? null;
    },
  }).data;
}

function AgentThreads({ functionSlug }: { functionSlug: string }) {
  const search = Route.useSearch();
  const navigate = useNavigate();
  const { filters, sort } = useMemo(() => fromThreadSearch(search), [search]);
  const scoped = useMemo(
    () => ({ ...filters, agent: functionSlug }),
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

  if (error) return <ErrorCard error={error} reset={() => refetch()} />;
  return (
    // The list pads itself; the page already does.
    <div className="-mx-8 -mb-14 -mt-8">
      <ThreadsTable
        threads={data?.threads ?? []}
        totals={data?.totals}
        filters={filters}
        onFiltersChange={(next) => update(next, sort)}
        sort={sort}
        onSortChange={(next) => update(filters, next)}
        agents={[]}
        isLoading={isPending}
        getThreadHref={({ thread }) => pathCreator.thread({ thread })}
        onOpen={({ thread }) =>
          navigate({ to: '/threads/$thread', params: { thread } })
        }
      />
    </div>
  );
}

function AgentPage() {
  const { functionSlug } = Route.useParams();
  const { tab = 'configuration' } = Route.useSearch();
  const navigate = useNavigate();
  const { data, error, isPending, refetch } = useAgents();
  const agent = data?.find((a) => a.slug === functionSlug);
  const appID = useAppID(functionSlug);

  const setTab = (next: AgentTab) =>
    navigate({
      to: '/agents/$functionSlug',
      params: { functionSlug },
      search: {
        tab: next === 'threads' ? 'threads' : undefined,
      },
      resetScroll: false,
    });

  return (
    <>
      <Header
        breadcrumb={[
          { text: 'Agents', href: pathCreator.agents() },
          { text: agent?.name ?? functionSlug },
        ]}
      />
      <ClientOnly>
        <div className="bg-canvasBase flex-1 overflow-y-auto">
          {error ? (
            <ErrorCard error={error} reset={() => refetch()} />
          ) : isPending ? null : agent ? (
            <AgentConfiguration
              agent={agent}
              functionHref={pathCreator.function({ functionSlug })}
              threadsHref={pathCreator.threads({ agent: functionSlug })}
              appHref={appID ? `/apps/app?id=${appID}` : undefined}
              tab={tab}
              onTabChange={setTab}
              threads={
                <InsightsGuard>
                  <AgentThreads functionSlug={functionSlug} />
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
