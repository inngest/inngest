import { useMemo, useState } from 'react';
import { StatusDot } from '@inngest/components/Status/StatusDot';
import { getStatusTextClass } from '@inngest/components/Status/statusClasses';
import { Time } from '@inngest/components/Time';

import { ListTable, type ListColumn } from './ListTable';
import { FilterBar, FilterSearch, FilterSelect, StatCard, StatCards, duration } from './primitives';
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
    cell: (row) => <span className="font-mono">{row.thread}</span>,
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
    sortValue: (row) => row.runs,
    cell: (row) => <span className={num}>{row.runs}</span>,
  },
  {
    id: 'toolCalls',
    header: 'Tool calls',
    align: 'right',
    sortValue: (row) => row.toolCalls,
    cell: (row) => <span className={num}>{row.toolCalls}</span>,
  },
  {
    id: 'runMs',
    header: 'Run time',
    align: 'right',
    sortValue: (row) => row.runMs,
    cell: (row) => <span className="text-muted font-mono text-xs">{duration(row.runMs)}</span>,
  },
  {
    id: 'lastActivity',
    header: 'Last activity',
    align: 'right',
    sortValue: (row) => new Date(row.lastActivityAt).getTime(),
    cell: (row) => (
      <span className="text-muted flex justify-end">
        <Time value={row.lastActivityAt} format="relative" />
      </span>
    ),
  },
];

const timeOptions = [
  { value: '', label: 'All' },
  { value: '1h', label: 'Last hour' },
  { value: '24h', label: 'Last 24 hours' },
  { value: '7d', label: 'Last 7 days' },
];
const windowMs: Record<string, number> = {
  '1h': 3_600_000,
  '24h': 86_400_000,
  '7d': 604_800_000,
};

const statusOptions = [
  { value: '', label: 'All' },
  { value: 'Running', label: 'Running' },
  { value: 'Failed', label: 'Failed' },
  { value: 'Completed', label: 'Completed' },
];

type Props = {
  threads: ThreadSummary[];
  isLoading: boolean;
  getThreadHref: (thread: ThreadSummary) => string;
  onOpen: (thread: ThreadSummary) => void;
};

export function ThreadsTable({ threads, isLoading, getThreadHref, onOpen }: Props) {
  const [time, setTime] = useState('');
  const [status, setStatus] = useState('');
  const [agent, setAgent] = useState('');
  const [search, setSearch] = useState('');

  const inWindow = useMemo(() => {
    if (!time) return threads;
    const cutoff = Date.now() - windowMs[time]!;
    return threads.filter((t) => new Date(t.lastActivityAt).getTime() >= cutoff);
  }, [threads, time]);

  const agentOptions = useMemo(
    () => [
      { value: '', label: 'All' },
      ...[...new Set(threads.map(agentName))].sort().map((a) => ({ value: a, label: a })),
    ],
    [threads]
  );

  const rows = useMemo(() => {
    const needle = search.trim().toLowerCase();
    return inWindow.filter(
      (t) =>
        (!status || t.status === status) &&
        (!agent || agentName(t) === agent) &&
        (!needle || t.thread.toLowerCase().includes(needle))
    );
  }, [inWindow, status, agent, search]);

  const failed = inWindow.filter((t) => t.status === 'Failed').length;
  const running = inWindow.filter((t) => t.status === 'Running').length;
  const filtered = Boolean(time || status || agent || search);

  return (
    <div className="flex flex-col gap-4 p-6">
      <StatCards>
        <StatCard label="Threads" value={inWindow.length} />
        <StatCard label="Running" value={running} />
        <StatCard
          label="Failed"
          value={failed}
          tone={failed > 0 ? 'error' : 'default'}
          detail={
            inWindow.length > 0 ? `/ ${Math.round((failed / inWindow.length) * 100)}%` : undefined
          }
        />
      </StatCards>
      <FilterBar
        onClear={
          filtered
            ? () => {
                setTime('');
                setStatus('');
                setAgent('');
                setSearch('');
              }
            : undefined
        }
      >
        <FilterSelect label="Time" value={time} options={timeOptions} onChange={setTime} />
        <FilterSelect label="Status" value={status} options={statusOptions} onChange={setStatus} />
        <FilterSelect label="Agent" value={agent} options={agentOptions} onChange={setAgent} />
        <FilterSearch value={search} onChange={setSearch} placeholder="Search by thread ID" />
      </FilterBar>
      <ListTable
        columns={columns}
        rows={rows}
        rowKey={(t) => t.thread}
        rowHref={getThreadHref}
        onOpen={onOpen}
        isLoading={isLoading}
        defaultSort={{ id: 'lastActivity', desc: true }}
        empty={
          threads.length === 0 ? (
            'No threads yet. A thread appears here when one of your agents takes its first message.'
          ) : (
            <>
              No threads match these filters.
              <button
                type="button"
                className="text-link ml-2 hover:underline"
                onClick={() => {
                  setTime('');
                  setStatus('');
                  setAgent('');
                  setSearch('');
                }}
              >
                Clear filters
              </button>
            </>
          )
        }
      />
    </div>
  );
}
