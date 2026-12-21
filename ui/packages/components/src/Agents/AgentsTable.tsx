import { useMemo, useState } from 'react';
import { Pill } from '@inngest/components/Pill';
import { Time } from '@inngest/components/Time';
import { RiPauseCircleLine } from '@remixicon/react';

import { ListTable, type ListColumn } from './ListTable';
import type { AgentSummary } from './agentTypes';
import { FilterBar, FilterSearch, IconBox, StatCard, StatCards, duration } from './primitives';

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
  // Top-level threads. An agent's own count includes threads it joined as a
  // helper, so the per-agent counts do not add up to this.
  threadCount?: number;
  getAgentHref: (agent: AgentSummary) => string;
  onOpen: (agent: AgentSummary) => void;
};

export function AgentsTable({ agents, isLoading, threadCount, getAgentHref, onOpen }: Props) {
  const [search, setSearch] = useState('');

  const rows = useMemo(() => {
    const needle = search.trim().toLowerCase();
    return agents.filter((a) => !needle || a.name.toLowerCase().includes(needle));
  }, [agents, search]);

  const runs = agents.reduce((sum, a) => sum + a.runs, 0);
  const failed = agents.reduce((sum, a) => sum + a.failedRuns, 0);

  return (
    <div className="flex flex-col gap-4 p-6">
      <StatCards>
        <StatCard label="Agents" value={agents.length} />
        <StatCard label="Threads" value={threadCount ?? '-'} />
        <StatCard
          label="Failed runs"
          value={failed}
          tone={failed > 0 ? 'error' : 'default'}
          detail={runs > 0 ? `/ ${Math.round((failed / runs) * 100)}%` : undefined}
        />
      </StatCards>
      <FilterBar onClear={search ? () => setSearch('') : undefined}>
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
                Clear filters
              </button>
            </>
          )
        }
      />
    </div>
  );
}
