import { useCallback, useMemo, useRef } from 'react';
import {
  AgentConfiguration,
  type AgentTab,
} from '@inngest/components/Agents/AgentConfiguration';
import { AgentMap } from '@inngest/components/Agents/AgentMap';
import { AgentOverview } from '@inngest/components/Agents/AgentOverview';
import { ThreadsTable } from '@inngest/components/Agents/ThreadsTable';
import { shortThreadKey } from '@inngest/components/Agents/threadShared';
import {
  defaultThreadSort,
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

import { useAgentMap } from '@/components/Agents/useAgentMap';
import {
  useAgentOverview,
  useHelpers,
  useNeedsAttention,
} from '@/components/Agents/useAgentOverview';
import { useAgentDefinitions } from '@/components/Agents/useAgents';
import { useLoadError } from '@/components/Agents/useLoadError';
import { useScrollMemory, useThreads } from '@/components/Agents/useThreads';
import { InsightsGuard } from '@/components/InsightsGuard';
import { pathCreator } from '@/utils/pathCreator';

type AgentSearch = Partial<ReturnType<typeof validateThreadSearch>> & {
  // Absent is the overview.
  tab?: 'threads' | 'configuration';
};

export const Route = createFileRoute('/_dashboard/agents/$functionSlug')({
  component: AgentPage,
  validateSearch: (search: Record<string, unknown>): AgentSearch => ({
    ...validateThreadSearch(search),
    agent: undefined,
    tab:
      search.tab === 'threads' || search.tab === 'configuration'
        ? search.tab
        : undefined,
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
  const query = useThreads(scoped, sort);
  const { data, isPending } = query;
  const loadError = useLoadError(query);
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

  return (
    <ThreadsTable
      threads={data?.threads ?? []}
      view={data?.view}
      totals={loadError ? undefined : data?.totals}
      loadError={loadError}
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
  const remember = useScrollMemory();
  const scroller = useRef<HTMLDivElement | null>(null);
  const attach = useCallback(
    (element: HTMLDivElement | null) => {
      scroller.current = element;
      remember(element);
    },
    [remember],
  );
  const { functionSlug } = Route.useParams();
  const search = Route.useSearch();
  const tab: AgentTab = search.tab ?? 'overview';
  const navigate = useNavigate();
  const agents = useAgentDefinitions();
  const { data, isPending } = agents;
  const agentsError = useLoadError(agents);
  const agent = data?.find((a) => a.slug === functionSlug);

  // The overview has no "Started by" filter, so it takes none.
  const filters = useMemo(() => {
    const { startedBy: _, ...shared } = fromThreadSearch(search).filters;
    return { ...shared, agent: functionSlug };
  }, [search, functionSlug]);
  const overview = useAgentOverview(filters, !!agent && tab === 'overview');
  const needsAttention = useNeedsAttention(functionSlug, filters.time);
  const helpers = useHelpers(agent?.address, filters.time, tab !== 'threads');
  const overviewError = useLoadError(overview);
  const map = useAgentMap(
    filters,
    agent?.name ?? '',
    !!agent && tab === 'overview',
  );
  const getHelper = (slug: string) => {
    const helper = data?.find((a) => a.slug === slug);
    if (!helper) return undefined;
    const window = search.time ? `?time=${search.time}` : '';
    return {
      name: helper.name,
      href: `${pathCreator.agent({ functionSlug: slug })}${window}`,
    };
  };

  const helperLinks = helpers.data?.flatMap((slug) => getHelper(slug) ?? []);

  const show = (nextSearch: AgentSearch, replace = false) =>
    navigate({
      to: '/agents/$functionSlug',
      params: { functionSlug },
      search: nextSearch,
      replace,
      resetScroll: false,
    });
  const setTab = (next: AgentTab) =>
    show({ ...search, tab: next === 'overview' ? undefined : next });
  // Links down the page lead to the top of another tab.
  const follow = async (nextSearch: AgentSearch) => {
    await show(nextSearch);
    scroller.current?.scrollTo(0, 0);
  };
  const threadsSearch = (status?: string): AgentSearch => ({
    ...toThreadSearch(
      { ...filters, status: status ?? filters.status },
      defaultThreadSort,
    ),
    agent: undefined,
    tab: 'threads',
  });
  const href = (next: AgentSearch) => {
    const query = new URLSearchParams(
      Object.entries(next).filter((e): e is [string, string] => Boolean(e[1])),
    ).toString();
    return `${pathCreator.agent({ functionSlug })}${query && `?${query}`}`;
  };
  const openThread = ({ thread }: { thread: string }) =>
    navigate({ to: '/threads/$thread', params: { thread } });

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
        <div ref={attach} className="bg-canvasBase flex-1 overflow-y-auto">
          {(agentsError && <div className="px-8 pt-8">{agentsError}</div>) ??
            (isPending ? null : agent ? (
              <AgentConfiguration
                agent={agent}
                functionHref={pathCreator.function({ functionSlug })}
                threadsHref={pathCreator.threads({ agent: functionSlug })}
                appHref={
                  agent.appID ? `/apps/app?id=${agent.appID}` : undefined
                }
                tab={tab}
                onTabChange={setTab}
                needsAttention={needsAttention.data}
                helpers={helperLinks}
                overview={
                  <InsightsGuard>
                    <AgentOverview
                      key={functionSlug}
                      agent={agent}
                      filters={filters}
                      onFiltersChange={(next) =>
                        show(
                          {
                            ...toThreadSearch(
                              next,
                              fromThreadSearch(search).sort,
                            ),
                            agent: undefined,
                            tab: undefined,
                          },
                          true,
                        )
                      }
                      data={overview.data}
                      loadError={overviewError}
                      // Drawn even with nothing to join, so that a filter never
                      // takes the panel away.
                      map={
                        map.data && (
                          <AgentMap id="overview-map" data={map.data} />
                        )
                      }
                      // A retry is not waited for again.
                      mapLoading={
                        (!map.data && !map.errorUpdateCount) ||
                        (!!agent.address &&
                          !helpers.data &&
                          !helpers.errorUpdateCount)
                      }
                      helpers={helperLinks}
                      getThreadHref={({ thread }) =>
                        pathCreator.thread({ thread })
                      }
                      onOpen={openThread}
                      threadsHref={(status) => href(threadsSearch(status))}
                      onViewThreads={(status) => follow(threadsSearch(status))}
                      configurationHref={href({
                        ...search,
                        tab: 'configuration',
                      })}
                      onViewConfiguration={() =>
                        follow({ ...search, tab: 'configuration' })
                      }
                    />
                  </InsightsGuard>
                }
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
            ))}
        </div>
      </ClientOnly>
    </>
  );
}
