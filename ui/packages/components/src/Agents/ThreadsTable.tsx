import { useEffect, useState } from 'react';
import { StatusDot } from '@inngest/components/Status/StatusDot';
import { getStatusTextClass } from '@inngest/components/Status/statusClasses';
import { Time } from '@inngest/components/Time';

import { ListTable, type ListColumn, type ListSort } from './ListTable';
import {
  FilterBar,
  FilterSearch,
  FilterSelect,
  StatCard,
  StatCards,
  duration,
  type FilterOption,
} from './primitives';
import {
  defaultThreadFilters,
  defaultTime,
  timeOptions,
  type ThreadFilters,
  type ThreadSort,
  type ThreadTotals,
} from './threadsQuery';
import type { ThreadSummary } from './types';

// A function slug is `<app>-<agent id>`.
function agentName({ app, leadAgent }: ThreadSummary): string {
  return leadAgent.startsWith(`${app}-`) ? leadAgent.slice(app.length + 1) : leadAgent;
}

const num = 'tabular-nums';

const columns: ListColumn<ThreadSummary>[] = [
  {
    id: 'status',
    header: 'Status',
    cell: (row) => {
      const status = row.status.toUpperCase();
      return (
        <div className="flex items-center gap-2">
          <StatusDot status={status} size="small" />
          <span className={getStatusTextClass(status)}>{row.status}</span>
        </div>
      );
    },
  },
  {
    id: 'thread',
    header: 'Thread',
    cell: (row) => (
      <span className="block max-w-[220px] truncate font-mono" title={row.thread}>
        {row.thread}
      </span>
    ),
  },
  {
    id: 'agent',
    header: 'Lead agent',
    cell: (row) => <span className="font-mono">{agentName(row)}</span>,
  },
  {
    id: 'runs',
    header: 'Runs',
    align: 'right',
    sortable: true,
    cell: (row) => <span className={num}>{row.runs}</span>,
  },
  {
    id: 'toolCalls',
    header: 'Tool calls',
    align: 'right',
    cell: (row) => <span className={num}>{row.toolCalls}</span>,
  },
  {
    id: 'runMs',
    header: 'Run time',
    align: 'right',
    sortable: true,
    cell: (row) => <span className="text-muted font-mono text-xs">{duration(row.runMs)}</span>,
  },
  {
    id: 'lastActivity',
    header: 'Last activity',
    align: 'right',
    sortable: true,
    cell: (row) => (
      <span className="text-muted flex justify-end">
        <Time value={row.lastActivityAt} format="relative" />
      </span>
    ),
  },
];

const statusOptions = [
  { value: '', label: 'All' },
  { value: 'Running', label: 'Running' },
  { value: 'Failed', label: 'Failed' },
  { value: 'Cancelled', label: 'Cancelled' },
  { value: 'Completed', label: 'Completed' },
];

type Props = {
  // The page of threads the filters and sort select; the query applies both.
  threads: ThreadSummary[];
  // Counts over every matching thread, not only the ones listed.
  totals: ThreadTotals | undefined;
  filters: ThreadFilters;
  onFiltersChange: (filters: ThreadFilters) => void;
  sort: ThreadSort;
  onSortChange: (sort: ThreadSort) => void;
  // Agents to filter by: value is the function slug, label the agent's name.
  agents: FilterOption[];
  isLoading: boolean;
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
  isLoading,
  getThreadHref,
  onOpen,
}: Props) {
  // The search box answers at once; the query follows when typing pauses.
  const [search, setSearch] = useState(filters.search);
  useEffect(() => {
    setSearch(filters.search);
  }, [filters.search]);
  useEffect(() => {
    if (search === filters.search) return;
    const timer = setTimeout(() => onFiltersChange({ ...filters, search }), 300);
    return () => clearTimeout(timer);
  }, [search, filters, onFiltersChange]);

  const set = (patch: Partial<ThreadFilters>) => onFiltersChange({ ...filters, ...patch });
  const clear = () => {
    setSearch('');
    onFiltersChange(defaultThreadFilters);
  };
  const narrowed = Boolean(filters.status || filters.agent || filters.search);
  const filtered = narrowed || filters.time !== defaultTime;
  const agentOptions = [{ value: '', label: 'All' }, ...agents];
  const hidden = totals ? totals.matching - threads.length : 0;

  return (
    <div className="flex flex-col gap-4 p-6">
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
              ? `/ ${Math.round((totals.failed / totals.threads) * 100)}%`
              : undefined
          }
        />
      </StatCards>
      <FilterBar onClear={filtered || search ? clear : undefined}>
        <FilterSelect
          label="Time"
          value={filters.time}
          options={timeOptions}
          onChange={(time) => set({ time })}
        />
        <FilterSelect
          label="Status"
          value={filters.status}
          options={statusOptions}
          onChange={(status) => set({ status })}
        />
        <FilterSelect
          label="Lead agent"
          value={filters.agent}
          options={agentOptions}
          onChange={(agent) => set({ agent })}
        />
        <FilterSearch value={search} onChange={setSearch} placeholder="Search by thread ID" />
      </FilterBar>
      <ListTable
        columns={columns}
        rows={threads}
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
            'No threads yet. A thread appears here when one of your agents takes its first message.'
          ) : !narrowed ? (
            <>
              No threads in this time range.
              <button
                type="button"
                className="text-link ml-2 hover:underline"
                onClick={() => set({ time: '' })}
              >
                Show all time
              </button>
            </>
          ) : (
            <>
              No threads match these filters.
              <button type="button" className="text-link ml-2 hover:underline" onClick={clear}>
                Clear filters
              </button>
            </>
          )
        }
      />
    </div>
  );
}
