import { useEffect, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { ListTable, type ListColumn, type ListSort } from './ListTable';
import { NoThreads } from './ZeroStates';
import {
  Ago,
  FilterBar,
  FilterSearch,
  FilterSelect,
  StatCard,
  StatCards,
  StatusLabel,
  cost,
  duration,
  linkClass,
  percent,
  withChosen,
  type FilterOption,
} from './primitives';
import { shortId, shortThreadKey } from './threadShared';
import {
  defaultThreadFilters,
  defaultTime,
  timeOptions,
  type ThreadFilters,
  type ThreadSort,
  type ThreadTotals,
} from './threadsQuery';
import type { ThreadSummary } from './types';

type Thread = ThreadSummary & { costUsd?: number };

// A function slug is `<app>-<agent id>`.
function agentName({ app, leadAgent }: ThreadSummary): string {
  return leadAgent.startsWith(`${app}-`) ? leadAgent.slice(app.length + 1) : leadAgent;
}

// `<agent>:<run that asked>.<count>:<who asked>`: the page already says the agent,
// and the next column who asked, so the rest is what tells two apart.
export function askedKey(key: string): string {
  const [, run, count] = /:([0-9A-Z]{26})\.(\d+)/.exec(key) ?? [];
  return run ? `${shortId(run)}.${count}` : shortThreadKey(key);
}

export const threadColumns: ListColumn<Thread>[] = [
  {
    id: 'status',
    header: 'Status',
    width: 116,
    cell: (row) => <StatusLabel status={row.status} />,
  },
  {
    id: 'thread',
    header: 'Thread',
    cell: (row) => (
      <span className="block" title={row.thread}>
        <span className="block truncate font-mono">
          {row.askedBy ? askedKey(row.thread) : row.thread}
        </span>
        {row.parentThread && (
          <span className="text-muted block truncate text-xs">
            in <span className="font-mono">{shortThreadKey(row.parentThread)}</span>
          </span>
        )}
      </span>
    ),
  },
  {
    id: 'agent',
    header: 'Lead agent',
    dropOrder: 5,
    width: 140,
    cell: (row) => (
      <span className="block truncate font-mono" title={agentName(row)}>
        {agentName(row)}
      </span>
    ),
  },
  {
    id: 'runs',
    header: 'Runs',
    dropOrder: 4,
    align: 'right',
    width: 60,
    sortable: true,
    cell: (row) => row.runs.toLocaleString(),
  },
  {
    id: 'toolCalls',
    header: 'Tool calls',
    dropOrder: 2,
    align: 'right',
    width: 84,
    cell: (row) => row.toolCalls.toLocaleString(),
  },
  {
    id: 'runMs',
    header: 'Run time',
    dropOrder: 1,
    align: 'right',
    width: 84,
    sortable: true,
    cell: (row) => <span className="text-muted font-mono text-xs">{duration(row.runMs)}</span>,
  },
  {
    id: 'cost',
    header: 'Est. cost',
    dropOrder: 3,
    align: 'right',
    width: 80,
    cell: (row) => (
      <span className="text-muted font-mono text-xs">{row.costUsd ? cost(row.costUsd) : '-'}</span>
    ),
  },
  {
    id: 'lastActivity',
    header: 'Last activity',
    align: 'right',
    width: 104,
    sortable: true,
    cell: (row) => (
      <span className="text-muted text-xs">
        <Ago value={row.lastActivityAt} />
      </span>
    ),
  },
];

// On an agent's own page, in the lead agent's place.
export const startedByColumn: ListColumn<Thread> = {
  id: 'startedBy',
  header: 'Started by',
  width: 140,
  cell: (row) => {
    if (!row.askedBy) return <span className="text-muted text-xs">Event or code</span>;
    // An agent of the same app goes by its name.
    const name = row.askedBy.startsWith(`${row.app}/`)
      ? row.askedBy.slice(row.app.length + 1)
      : row.askedBy;
    return (
      <span className="block truncate font-mono" title={row.askedBy}>
        {name}
      </span>
    );
  },
};

const startedByOptions = [
  { value: '', label: 'All' },
  { value: 'events', label: 'Events or code' },
  { value: 'agent', label: 'Another agent' },
];

export const statusOptions = [
  { value: '', label: 'All' },
  { value: 'Running', label: 'Running' },
  { value: 'Completed', label: 'Completed' },
  { value: 'Failed', label: 'Failed' },
  { value: 'Cancelled', label: 'Cancelled' },
  { value: 'Attention', label: 'Failed or cancelled' },
];

// Whether the environment records cost, so loading holds the right number of cards.
let seenCost = true;

// The search box answers at once; the query follows when typing pauses.
export function useSearchDraft<F extends { search: string }>(
  filters: F,
  onFiltersChange: (filters: F) => void
) {
  const [search, setSearch] = useState(filters.search);
  useEffect(() => {
    setSearch(filters.search);
  }, [filters.search]);
  useEffect(() => {
    if (search === filters.search) return;
    const timer = setTimeout(() => onFiltersChange({ ...filters, search }), 300);
    return () => clearTimeout(timer);
  }, [search, filters, onFiltersChange]);
  return [search, setSearch] as const;
}

type Props = {
  // The page of threads the filters and sort select; the query applies both.
  threads: Thread[];
  // Counts over every matching thread, not only the ones listed.
  totals: ThreadTotals | undefined;
  filters: ThreadFilters;
  onFiltersChange: (filters: ThreadFilters) => void;
  sort: ThreadSort;
  onSortChange: (sort: ThreadSort) => void;
  // Agents to filter by: value is the function slug, label the agent's name.
  agents: FilterOption[];
  // Tools to filter by; the filter is not offered without them.
  tools?: string[];
  // Holds the tool filter's place while the tools are fetched.
  toolsLoading?: boolean;
  // For a list already scoped to one agent.
  hideStats?: boolean;
  hideAgent?: boolean;
  // For an agent's own page: says who started each thread and filters by it.
  showStartedBy?: boolean;
  // Inside a page that already pads its content.
  embedded?: boolean;
  // Given when no thread has ever started: where the agents are, or are added.
  setup?: { href: string; onOpen: () => void; hasAgents?: boolean };
  isLoading: boolean;
  // The filters and sort `threads` answer, which lag while a new one loads.
  view?: string;
  // Takes the content's place below the filters, which stay usable.
  loadError?: React.ReactNode;
  getThreadHref: (thread: ThreadSummary) => string;
  onOpen: (thread: ThreadSummary) => void;
};

export function ThreadsTable({
  threads,
  totals,
  filters,
  onFiltersChange,
  sort,
  onSortChange,
  agents,
  tools = [],
  toolsLoading = false,
  hideStats = false,
  hideAgent = false,
  showStartedBy = false,
  embedded = false,
  setup,
  isLoading,
  view,
  loadError,
  getThreadHref,
  onOpen,
}: Props) {
  const [search, setSearch] = useSearchDraft(filters, onFiltersChange);

  // Most agents only ever start one way, so it is offered once another agent has.
  const [seenAsked, setSeenAsked] = useState(false);
  const asked = threads.some((thread) => thread.askedBy);
  useEffect(() => {
    if (asked) setSeenAsked(true);
  }, [asked]);
  const withStartedBy = showStartedBy && (asked || seenAsked || Boolean(filters.startedBy));

  const set = (patch: Partial<ThreadFilters>) => onFiltersChange({ ...filters, ...patch });
  const clear = () => {
    setSearch('');
    onFiltersChange(defaultThreadFilters);
  };
  const narrowed = Boolean(
    filters.status || filters.agent || filters.tool || filters.startedBy || filters.search
  );
  const agentOptions = [{ value: '', label: 'All' }, ...agents];
  const toolOptions = [
    { value: '', label: 'All' },
    ...tools.map((name) => ({ value: name, label: name })),
  ];
  // A filter that matches nothing has no cost to tell by.
  const known = totals && totals.matching > 0;
  // Without the cards, the listed rows say whether there is a cost to show.
  const costed = hideStats
    ? threads.some((t) => t.costUsd !== undefined)
    : totals?.cost_usd !== undefined;
  const hasCost = known ? costed : seenCost;
  if (known) seenCost = hasCost;
  const shownColumns = threadColumns
    .flatMap((c) => (withStartedBy && c.id === 'thread' ? [c, startedByColumn] : [c]))
    .filter((c) => (hasCost || c.id !== 'cost') && !(hideAgent && c.id === 'agent'));
  const hidden = totals ? totals.matching - threads.length : 0;

  if (setup && !loadError && !isLoading && !narrowed && threads.length === 0) {
    return <NoThreads setupHref={setup.href} onSetup={setup.onOpen} hasAgents={setup.hasAgents} />;
  }

  return (
    <div className={cn('flex flex-col gap-4 text-sm', !embedded && 'px-8 pb-14 pt-8')}>
      {!hideStats && (
        <StatCards>
          <StatCard label="Threads" value={totals ? totals.threads.toLocaleString() : '-'} />
          <StatCard label="Running" value={totals ? totals.running.toLocaleString() : '-'} />
          <StatCard
            label="Failed"
            value={totals ? totals.failed.toLocaleString() : '-'}
            tone={totals && totals.failed > 0 ? 'error' : 'default'}
            action={
              totals && totals.failed > 0 && filters.status !== 'Failed'
                ? { label: 'View', onClick: () => set({ status: 'Failed' }) }
                : undefined
            }
            detail={
              totals && totals.threads > 0
                ? `/ ${percent(totals.failed, totals.threads)}`
                : undefined
            }
          />
          {hasCost && (
            <StatCard
              label="Est. cost"
              value={totals?.cost_usd === undefined ? '-' : cost(totals.cost_usd)}
            />
          )}
        </StatCards>
      )}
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
        {withStartedBy && (
          <FilterSelect
            label="Started by"
            value={filters.startedBy ?? ''}
            options={startedByOptions}
            onChange={(startedBy) => set({ startedBy })}
          />
        )}
        {!hideAgent && (
          <FilterSelect
            label="Agent"
            value={filters.agent}
            options={withChosen(agentOptions, filters.agent)}
            onChange={(agent) => set({ agent })}
          />
        )}
        {(toolsLoading || tools.length > 0) && (
          <FilterSelect
            label="Tool"
            value={filters.tool ?? ''}
            options={withChosen(toolOptions, filters.tool ?? '')}
            onChange={(tool) => set({ tool })}
          />
        )}
        <FilterSearch value={search} onChange={setSearch} placeholder="Search by thread ID" />
      </FilterBar>
      {loadError ?? (
        <ListTable
          columns={shownColumns}
          rows={threads}
          view={view}
          rowKey={(t) => t.thread}
          rowHref={getThreadHref}
          onOpen={onOpen}
          isLoading={isLoading}
          sort={sort}
          onSortChange={(next: ListSort) => onSortChange(next as ThreadSort)}
          footer={
            hidden > 0
              ? `Showing the first ${threads.length.toLocaleString()} of ${(
                  totals?.matching ?? 0
                ).toLocaleString()} threads in this order. Filter or search to reach the rest.`
              : undefined
          }
          empty={
            !narrowed && !filters.time ? (
              `No threads yet. A thread appears here when ${
                hideAgent ? 'this agent' : 'one of your agents'
              } takes its first message.`
            ) : !narrowed ? (
              <>
                No threads in this time range.
                <button
                  type="button"
                  className={cn('ml-2', linkClass)}
                  onClick={() => set({ time: '' })}
                >
                  Show all time
                </button>
              </>
            ) : (
              <>
                No threads match these filters.
                <button type="button" className={cn('ml-2', linkClass)} onClick={clear}>
                  Clear filters
                </button>
              </>
            )
          }
        />
      )}
    </div>
  );
}
