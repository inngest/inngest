import { useMemo } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { ListTable, type ListColumn, type ListSort } from './ListTable';
import { useSearchDraft } from './ThreadsTable';
import { NoAgents } from './ZeroStates';
import type { AgentSummary } from './agentTypes';
import {
  Ago,
  FilterBar,
  FilterSearch,
  FilterSelect,
  IconBox,
  StatCard,
  StatCards,
  cost,
  duration,
  linkClass,
  percent,
  useTick,
  withChosen,
} from './primitives';
import { defaultTime, timeOptions, type ThreadTotals } from './threadsQuery';

function errorRate(a: AgentSummary): number {
  return a.runs > 0 ? a.failedRuns / a.runs : 0;
}

type Agent = AgentSummary & { costUsd?: number };

// Whether the environment records cost, so loading holds the right number of cards.
let seenCost = true;

export type AgentFilters = {
  // The window the counts cover; every agent is listed whatever it is.
  time: string;
  search: string;
  tool: string;
};

const columns: ListColumn<Agent>[] = [
  {
    id: 'name',
    header: 'Agent',
    sortValue: (a) => a.name,
    cell: (a) => (
      <div className="flex items-center gap-2.5">
        <IconBox kind="agent" />
        <span className="truncate font-mono" title={a.name}>
          {a.name}
        </span>
      </div>
    ),
  },
  {
    id: 'threads',
    header: 'Threads',
    align: 'right',
    width: 88,
    sortValue: (a) => a.threads,
    cell: (a) => a.threads.toLocaleString(),
  },
  {
    id: 'errorRate',
    header: 'Error rate',
    align: 'right',
    width: 96,
    sortValue: errorRate,
    cell: (a) => (a.runs > 0 ? percent(a.failedRuns, a.runs) : '-'),
  },
  {
    id: 'avgModel',
    header: 'Avg model time',
    dropOrder: 1,
    align: 'right',
    width: 130,
    sortValue: (a) => a.avgModelMs ?? -1,
    cell: (a) => (
      <span className="text-muted font-mono text-xs">
        {a.avgModelMs == null ? '-' : duration(a.avgModelMs)}
      </span>
    ),
  },
  {
    id: 'toolCalls',
    header: 'Tool calls',
    dropOrder: 3,
    align: 'right',
    width: 96,
    sortValue: (a) => a.toolCalls,
    cell: (a) => a.toolCalls.toLocaleString(),
  },
  {
    id: 'cost',
    header: 'Est. cost',
    dropOrder: 2,
    align: 'right',
    width: 96,
    sortValue: (a) => a.costUsd ?? 0,
    cell: (a) => (
      <span className="text-muted font-mono text-xs">{a.costUsd ? cost(a.costUsd) : '-'}</span>
    ),
  },
  {
    id: 'lastActivity',
    header: 'Last activity',
    align: 'right',
    width: 110,
    // Everything that reads "Now" is equal, or busy agents keep swapping places.
    sortValue: (a) => {
      const at = a.lastActivityAt ? new Date(a.lastActivityAt).getTime() : 0;
      return Date.now() - at < 60_000 ? Infinity : at;
    },
    cell: (a) => (
      <span className="text-muted text-xs">
        {a.lastActivityAt ? <Ago value={a.lastActivityAt} /> : '-'}
      </span>
    ),
  },
];

type Props = {
  agents: Agent[];
  isLoading: boolean;
  // Takes the content's place below the filters, which stay usable.
  loadError?: React.ReactNode;
  // Counts over top-level threads. An agent's own count includes threads it
  // joined as a helper, so the per-agent counts do not add up to these.
  threadTotals?: ThreadTotals;
  // Opens the threads list on the failed threads of the same window.
  onViewFailed: () => void;
  filters: AgentFilters;
  onFiltersChange: (filters: AgentFilters) => void;
  // Held by the caller so that it outlasts leaving the page.
  sort?: ListSort;
  onSortChange?: (sort: ListSort) => void;
  getAgentHref: (agent: AgentSummary) => string;
  onOpen: (agent: AgentSummary) => void;
};

export function AgentsTable({
  agents,
  isLoading,
  loadError,
  threadTotals,
  onViewFailed,
  filters,
  onFiltersChange,
  sort,
  onSortChange,
  getAgentHref,
  onOpen,
}: Props) {
  const [search, setSearch] = useSearchDraft(filters, onFiltersChange);
  // An agent leaves "Now", and its place among them, without any new data.
  useTick();
  const { time, tool } = filters;
  const set = (patch: Partial<AgentFilters>) => onFiltersChange({ ...filters, ...patch });

  const rows = useMemo(() => {
    const needle = search.trim().toLowerCase();
    return agents.filter(
      (a) =>
        (!needle || a.name.toLowerCase().includes(needle)) &&
        (!tool || a.tools.some((t) => t.name === tool))
    );
  }, [agents, search, tool]);
  const toolOptions = [
    { value: '', label: 'All' },
    ...[...new Set(agents.flatMap((a) => a.tools.map((t) => t.name)))]
      .sort()
      .map((name) => ({ value: name, label: name })),
  ];
  // The column and card appear only once a model call has recorded a cost.
  const totalCost = agents.reduce((sum, a) => sum + (a.costUsd ?? 0), 0);
  const unknown = isLoading || Boolean(loadError);
  const hasCost = unknown ? seenCost : totalCost > 0;
  if (!unknown) seenCost = hasCost;
  const shownColumns = hasCost ? columns : columns.filter((c) => c.id !== 'cost');

  if (!unknown && agents.length === 0) return <NoAgents />;

  const clear = () => {
    setSearch('');
    onFiltersChange({ time: defaultTime, search: '', tool: '' });
  };

  return (
    <div className="flex flex-col gap-4 px-8 pb-14 pt-8 text-sm">
      <StatCards>
        <StatCard label="Agents" value={unknown ? '-' : agents.length} />
        <StatCard
          label="Threads"
          value={threadTotals ? threadTotals.threads.toLocaleString() : '-'}
        />
        <StatCard
          label="Failed"
          value={threadTotals ? threadTotals.failed.toLocaleString() : '-'}
          tone={threadTotals && threadTotals.failed > 0 ? 'error' : 'default'}
          detail={
            threadTotals && threadTotals.threads > 0
              ? `/ ${percent(threadTotals.failed, threadTotals.threads)}`
              : undefined
          }
          action={
            threadTotals && threadTotals.failed > 0
              ? { label: 'View', onClick: onViewFailed }
              : undefined
          }
        />
        {hasCost && <StatCard label="Est. cost" value={unknown ? '-' : cost(totalCost)} />}
      </StatCards>
      <FilterBar onClear={clear}>
        <FilterSelect
          label="Time"
          value={time}
          defaultValue={defaultTime}
          options={timeOptions}
          onChange={(time) => set({ time })}
        />
        <FilterSelect
          label="Tool"
          value={tool}
          options={withChosen(toolOptions, tool)}
          onChange={(tool) => set({ tool })}
        />
        <FilterSearch value={search} onChange={setSearch} placeholder="Search by agent name" />
      </FilterBar>
      {loadError ?? (
        <ListTable
          columns={shownColumns}
          rows={rows}
          view={`${tool} ${search}`}
          rowKey={(a) => a.slug}
          rowHref={getAgentHref}
          onOpen={onOpen}
          isLoading={isLoading}
          defaultSort={{ id: 'lastActivity', desc: true }}
          sort={sort}
          onSortChange={onSortChange}
          empty={
            <>
              No agents match these filters.
              <button type="button" className={cn('ml-2', linkClass)} onClick={clear}>
                Clear filters
              </button>
            </>
          }
        />
      )}
    </div>
  );
}
