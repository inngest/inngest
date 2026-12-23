import { useMemo, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { ListTable, type ListColumn } from './ListTable';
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
} from './primitives';
import { defaultTime, timeOptions, type ThreadTotals } from './threadsQuery';

const num = 'tabular-nums';

function errorRate(a: AgentSummary): number {
  return a.runs > 0 ? a.failedRuns / a.runs : 0;
}

type Agent = AgentSummary & { costUsd?: number };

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
    cell: (a) => <span className={num}>{a.threads}</span>,
  },
  {
    id: 'errorRate',
    header: 'Error rate',
    align: 'right',
    width: 96,
    sortValue: errorRate,
    cell: (a) => (
      <span className={num}>{a.runs > 0 ? `${Math.round(errorRate(a) * 100)}%` : '-'}</span>
    ),
  },
  {
    id: 'avgModel',
    header: 'Avg model time',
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
    align: 'right',
    width: 96,
    sortValue: (a) => a.toolCalls,
    cell: (a) => <span className={num}>{a.toolCalls.toLocaleString()}</span>,
  },
  {
    id: 'cost',
    header: 'Est. cost',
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
    sortValue: (a) => (a.lastActivityAt ? new Date(a.lastActivityAt).getTime() : 0),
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
  // Counts over top-level threads. An agent's own count includes threads it
  // joined as a helper, so the per-agent counts do not add up to these.
  threadTotals?: ThreadTotals;
  // Opens the threads list on the failed threads of the same window.
  onViewFailed: () => void;
  // The window the counts cover; every agent is listed whatever it is.
  time: string;
  onTimeChange: (time: string) => void;
  getAgentHref: (agent: AgentSummary) => string;
  onOpen: (agent: AgentSummary) => void;
};

export function AgentsTable({
  agents,
  isLoading,
  threadTotals,
  onViewFailed,
  time,
  onTimeChange,
  getAgentHref,
  onOpen,
}: Props) {
  const [search, setSearch] = useState('');
  const [tool, setTool] = useState('');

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
  const shownColumns = totalCost > 0 ? columns : columns.filter((c) => c.id !== 'cost');

  if (!isLoading && agents.length === 0) return <NoAgents />;

  const clear = () => {
    setSearch('');
    setTool('');
    if (time !== defaultTime) onTimeChange(defaultTime);
  };

  return (
    <div className="flex flex-col gap-4 px-8 pb-14 pt-8">
      <StatCards>
        <StatCard label="Agents" value={agents.length} />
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
              ? `/ ${Math.round((threadTotals.failed / threadTotals.threads) * 100)}%`
              : undefined
          }
          action={
            threadTotals && threadTotals.failed > 0
              ? { label: 'View', onClick: onViewFailed }
              : undefined
          }
        />
        {totalCost > 0 && <StatCard label="Est. cost" value={cost(totalCost)} />}
      </StatCards>
      <FilterBar onClear={clear}>
        <FilterSelect
          label="Time"
          value={time}
          defaultValue={defaultTime}
          options={timeOptions}
          onChange={onTimeChange}
        />
        <FilterSelect label="Tool" value={tool} options={toolOptions} onChange={setTool} />
        <FilterSearch value={search} onChange={setSearch} placeholder="Search by agent name" />
      </FilterBar>
      <ListTable
        columns={shownColumns}
        rows={rows}
        rowKey={(a) => a.slug}
        rowHref={getAgentHref}
        onOpen={onOpen}
        isLoading={isLoading}
        defaultSort={{ id: 'lastActivity', desc: true }}
        empty={
          <>
            No agents match these filters.
            <button type="button" className={cn('ml-2', linkClass)} onClick={clear}>
              Clear filters
            </button>
          </>
        }
      />
    </div>
  );
}
