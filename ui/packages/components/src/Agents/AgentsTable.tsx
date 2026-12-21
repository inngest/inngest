import { useMemo, useState } from 'react';
import { Pill } from '@inngest/components/Pill';
import { Time } from '@inngest/components/Time';
import { RiPauseCircleLine } from '@remixicon/react';

import { ListTable, type ListColumn } from './ListTable';
import type { AgentSummary } from './agentTypes';
import {
  FilterBar,
  FilterSearch,
  FilterSelect,
  IconBox,
  StatCard,
  StatCards,
  duration,
} from './primitives';
import { defaultTime, timeOptions, type ThreadTotals } from './threadsQuery';

const num = 'tabular-nums';

function errorRate(a: AgentSummary): number {
  return a.runs > 0 ? a.failedRuns / a.runs : 0;
}

const columns: ListColumn<AgentSummary>[] = [
  {
    id: 'name',
    header: 'Agent',
    sortValue: (a) => a.name,
    cell: (a) => (
      <div className="flex items-center gap-3">
        <IconBox kind="agent" />
        <span className="font-mono">{a.name}</span>
        {a.paused && (
          <Pill kind="warning" icon={<RiPauseCircleLine className="h-4 w-4" />} iconSide="left">
            Paused
          </Pill>
        )}
      </div>
    ),
  },
  {
    id: 'threads',
    header: 'Threads',
    align: 'right',
    sortValue: (a) => a.threads,
    cell: (a) => <span className={num}>{a.threads}</span>,
  },
  {
    id: 'errorRate',
    header: 'Error rate',
    align: 'right',
    sortValue: errorRate,
    cell: (a) => (
      <span className={num}>{a.runs > 0 ? `${Math.round(errorRate(a) * 100)}%` : '-'}</span>
    ),
  },
  {
    id: 'avgModel',
    header: 'Avg model time',
    align: 'right',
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
    sortValue: (a) => a.toolCalls,
    cell: (a) => <span className={num}>{a.toolCalls.toLocaleString()}</span>,
  },
  {
    id: 'lastActivity',
    header: 'Last activity',
    align: 'right',
    sortValue: (a) => (a.lastActivityAt ? new Date(a.lastActivityAt).getTime() : 0),
    cell: (a) => (
      <span className="text-muted flex justify-end">
        {a.lastActivityAt ? <Time value={a.lastActivityAt} format="relative" /> : '-'}
      </span>
    ),
  },
];

type Props = {
  agents: AgentSummary[];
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

  const rows = useMemo(() => {
    const needle = search.trim().toLowerCase();
    return agents.filter((a) => !needle || a.name.toLowerCase().includes(needle));
  }, [agents, search]);

  const clear = () => {
    setSearch('');
    if (time !== defaultTime) onTimeChange(defaultTime);
  };

  return (
    <div className="flex flex-col gap-4 p-6">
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
      </StatCards>
      <FilterBar onClear={search || time !== defaultTime ? clear : undefined}>
        <FilterSelect label="Stats" value={time} options={timeOptions} onChange={onTimeChange} />
        <FilterSearch value={search} onChange={setSearch} placeholder="Search by agent name" />
      </FilterBar>
      <ListTable
        columns={columns}
        rows={rows}
        rowKey={(a) => a.slug}
        rowHref={getAgentHref}
        onOpen={onOpen}
        isLoading={isLoading}
        defaultSort={{ id: 'lastActivity', desc: true }}
        empty={
          agents.length === 0 ? (
            'No agents yet. Agents appear here after an app that defines them syncs.'
          ) : (
            <>
              No agents match this search.
              <button
                type="button"
                className="text-link ml-2 hover:underline"
                onClick={() => setSearch('')}
              >
                Clear search
              </button>
            </>
          )
        }
      />
    </div>
  );
}
