import { cn } from '@inngest/components/utils/classNames';

import { AboutCard } from './AboutCard';
import { ListTable, type ListColumn } from './ListTable';
import { ThreadsChart } from './ThreadsChart';
import { startedByColumn, statusOptions, threadColumns, useSearchDraft } from './ThreadsTable';
import type { AgentConfig } from './agentTypes';
import type { Bucket, BucketStep } from './overviewQuery';
import {
  FilterBar,
  FilterSearch,
  FilterSelect,
  StatCard,
  StatCards,
  cost,
  linkClass,
} from './primitives';
import { defaultThreadFilters, defaultTime, timeOptions, type ThreadFilters } from './threadsQuery';
import type { ThreadStatus, ThreadSummary } from './types';

export type AgentOverviewData = {
  // The filters this answers.
  view?: string;
  buckets: Bucket[];
  step: BucketStep;
  // Every thread the filters match, by status.
  counts: Record<ThreadStatus, number>;
  // Absent when no cost was recorded.
  costUsd?: number;
  recent: ThreadSummary[];
  // The newest failed and cancelled threads.
  attention: ThreadSummary[];
  // Function slugs of the agents this one asked in the time range.
  helpers: string[];
};

export const overviewRows = 5;

type Props = {
  agent: AgentConfig;
  filters: ThreadFilters;
  onFiltersChange: (filters: ThreadFilters) => void;
  // Absent until the first answer.
  data: AgentOverviewData | undefined;
  // Takes the content's place below the filters, which stay usable.
  loadError?: React.ReactNode;
  // Where a helper's page is, for those that are agents.
  getHelper: (slug: string) => { name: string; href: string } | undefined;
  getThreadHref: (thread: ThreadSummary) => string;
  onOpen: (thread: ThreadSummary) => void;
  // The Threads tab with these filters and, when given, this status.
  threadsHref: (status?: string) => string;
  onViewThreads: (status?: string) => void;
  configurationHref: string;
  onViewConfiguration: () => void;
  // The agent map, over the same time.
  map?: React.ReactNode;
  mapLoading?: boolean;
};

// Whether the environment records cost, so loading holds the card's place.
let seenCost = true;

const column = (id: string, patch: Partial<ListColumn<ThreadSummary>>) => ({
  ...(threadColumns.find((c) => c.id === id) as ListColumn<ThreadSummary>),
  ...patch,
});

function columnsFor(rows: ThreadSummary[]): ListColumn<ThreadSummary>[] {
  return [
    column('status', { width: 150 }),
    column('thread', {}),
    ...(rows.some((t) => t.askedBy)
      ? [{ ...(startedByColumn as ListColumn<ThreadSummary>), width: 160 }]
      : []),
    column('lastActivity', { header: 'Updated at', width: 130, sortable: false }),
  ];
}

// An anchor, so it opens in a new tab, that otherwise navigates in the app.
function ViewLink({
  href,
  onClick,
  children,
}: {
  href: string;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <a
      href={href}
      className={cn('rounded', linkClass)}
      onClick={(event) => {
        if (event.metaKey || event.ctrlKey || event.shiftKey) return;
        event.preventDefault();
        onClick();
      }}
    >
      {children}
    </a>
  );
}

function Section({
  title,
  link,
  children,
}: {
  title: string;
  link: React.ReactNode;
  children: React.ReactNode;
}) {
  return (
    <section aria-label={title} className="flex flex-col gap-4">
      <div className="flex items-center justify-between gap-3">
        <h2 className="text-basis text-base font-medium">{title}</h2>
        {link}
      </div>
      {children}
    </section>
  );
}

export function AgentOverview({
  agent,
  filters,
  onFiltersChange,
  data,
  loadError,
  getHelper,
  getThreadHref,
  onOpen,
  threadsHref,
  onViewThreads,
  configurationHref,
  onViewConfiguration,
  map,
  mapLoading = false,
}: Props) {
  const [search, setSearch] = useSearchDraft(filters, onFiltersChange);
  const set = (patch: Partial<ThreadFilters>) => onFiltersChange({ ...filters, ...patch });
  const clear = () => {
    setSearch('');
    onFiltersChange(defaultThreadFilters);
  };
  const narrowed = Boolean(filters.status || filters.tool || filters.search);

  const counts = data?.counts;
  const threads = counts ? Object.values(counts).reduce((a, b) => a + b, 0) : undefined;
  const attention = counts ? counts.Failed + counts.Cancelled : 0;
  // No matching thread says nothing about whether cost is recorded.
  if (threads) seenCost = data?.costUsd !== undefined;

  const empty = narrowed ? (
    <>
      No threads match these filters.
      <button type="button" className={cn('ml-2 rounded', linkClass)} onClick={clear}>
        Clear filters
      </button>
    </>
  ) : filters.time ? (
    <>
      No threads in this time range.
      <button
        type="button"
        className={cn('ml-2 rounded', linkClass)}
        onClick={() => set({ time: '' })}
      >
        Show all time
      </button>
    </>
  ) : (
    'No threads yet. A thread appears here when this agent takes its first message.'
  );

  const helpers = (data?.helpers ?? []).flatMap((slug) => getHelper(slug) ?? []);

  // View all shows the status the rows actually have.
  const attentionStatus = !counts?.Cancelled
    ? 'Failed'
    : !counts.Failed
    ? 'Cancelled'
    : 'Attention';

  return (
    <>
      <FilterBar onClear={clear}>
        <FilterSelect
          label="Time"
          value={filters.time}
          defaultValue={defaultTime}
          options={timeOptions}
          onChange={(time) => set({ time })}
        />
        <FilterSelect
          label="Status"
          value={filters.status}
          options={statusOptions}
          onChange={(status) => set({ status })}
        />
        {agent.tools.length > 0 && (
          <FilterSelect
            label="Tool"
            value={filters.tool ?? ''}
            options={[
              { value: '', label: 'All' },
              ...agent.tools.map((t) => ({ value: t.name, label: t.name })),
            ]}
            onChange={(tool) => set({ tool })}
          />
        )}
        <FilterSearch value={search} onChange={setSearch} placeholder="Search by thread ID" />
      </FilterBar>

      {/* About is the agent's definition, so a failed read leaves it. */}
      <div className="flex flex-col gap-4 lg:flex-row lg:items-start">
        <div className="flex min-w-0 flex-1 flex-col gap-4">
          {loadError ?? (
            <>
              <StatCards>
                <StatCard
                  label="Threads"
                  value={threads === undefined ? '-' : threads.toLocaleString()}
                  detail={counts ? `/ ${counts.Failed.toLocaleString()} failed` : undefined}
                />
                {(data?.costUsd !== undefined || (!threads && seenCost)) && (
                  <StatCard
                    label="Est. cost"
                    value={data?.costUsd === undefined ? '-' : cost(data.costUsd)}
                    detail={
                      data?.costUsd !== undefined && threads
                        ? `/ ${cost(data.costUsd / threads)} per thread`
                        : undefined
                    }
                  />
                )}
              </StatCards>
              <ThreadsChart
                buckets={data?.buckets ?? []}
                step={data?.step ?? { count: 1, unit: 'hour' }}
                empty={data ? empty : undefined}
                loading={!data}
              />
            </>
          )}
        </div>
        <div className="flex w-full shrink-0 flex-col gap-4 lg:w-[320px]">
          <AboutCard agent={agent} helpers={helpers} full>
            <ViewLink href={configurationHref} onClick={onViewConfiguration}>
              View full definition
            </ViewLink>
          </AboutCard>
        </div>
      </div>

      {!loadError && (
        <>
          {/* Comes in at once: About and the map grow as they load, and would push it. */}
          {data && !mapLoading && (
            <>
              {map}

              {data.attention.length > 0 && (
                <Section
                  title="Needs attention"
                  link={
                    <ViewLink
                      href={threadsHref(attentionStatus)}
                      onClick={() => onViewThreads(attentionStatus)}
                    >
                      View all {attention.toLocaleString()}
                    </ViewLink>
                  }
                >
                  <ListTable
                    columns={columnsFor(data.attention)}
                    rows={data.attention}
                    rowKey={(t) => t.thread}
                    rowHref={getThreadHref}
                    onOpen={onOpen}
                    view={data.view}
                    empty={null}
                  />
                </Section>
              )}

              <Section
                title="Recent threads"
                link={
                  <ViewLink href={threadsHref()} onClick={() => onViewThreads()}>
                    View all threads
                  </ViewLink>
                }
              >
                <ListTable
                  columns={columnsFor(data.recent)}
                  rows={data.recent}
                  rowKey={(t) => t.thread}
                  rowHref={getThreadHref}
                  onOpen={onOpen}
                  view={data.view}
                  empty={empty}
                />
              </Section>
            </>
          )}
        </>
      )}
    </>
  );
}
