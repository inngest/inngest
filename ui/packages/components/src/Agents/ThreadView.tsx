import { useEffect, useMemo, useState } from 'react';
import { Time } from '@inngest/components/Time';

import { EmptyMatches, RunCard } from './Conversation';
import { Details, findItem } from './DetailsPanel';
import { Timeline } from './Timeline';
import { Field, FilterBar, FilterSearch, FilterSelect, Panel, duration } from './primitives';
import {
  StatusLabel,
  errorSummary,
  matchingKeys,
  noFilters,
  runWorkMs,
  statusLabel,
  turnsOf,
  visibleItems,
  type Filters,
} from './threadShared';
import type { Thread, ThreadItem } from './threadTypes';

function options(label: string, values: string[]) {
  return [{ value: '', label }, ...[...new Set(values)].map((value) => ({ value, label: value }))];
}

// What DetailsPanel takes. `item` undefined means the thread itself.
const DetailsRail = Details as unknown as React.ComponentType<{
  thread: Thread;
  item: ThreadItem | undefined;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onClose: () => void;
  getRunHref: (runId: string) => string;
}>;

type Props = {
  thread: Thread;
  getRunHref: (runId: string) => string;
};

export function ThreadView({ thread, getRunHref }: Props) {
  const [selected, setSelected] = useState<string>();
  const [panelOpen, setPanelOpen] = useState(false);
  const [filters, setFilters] = useState<Filters>(noFilters);
  const [collapsed, setCollapsed] = useState<string[]>([]);
  const item = findItem(thread, selected);
  const set = (patch: Partial<Filters>) => setFilters((current) => ({ ...current, ...patch }));

  useEffect(() => {
    if (!selected) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setSelected(undefined);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [selected]);

  // Selecting opens the panel; clicking the selected item again deselects it.
  const onSelect = (key: string) => {
    if (selected !== key) setPanelOpen(true);
    setSelected(selected === key ? undefined : key);
  };
  const onSelectFromTimeline = (key: string) => {
    setSelected(key);
    setPanelOpen(true);
    document.getElementById(key)?.scrollIntoView({ block: 'center', behavior: 'smooth' });
  };

  // What the failure banner points at: the failed turn, else the failed run.
  const failedRun =
    thread.status === 'FAILED'
      ? [...thread.runs].reverse().find((run) => run.status === 'FAILED')
      : undefined;
  const failedTurn = failedRun && turnsOf(failedRun).find((turn) => turn.error);
  const failure = failedTurn?.error
    ? { key: failedTurn.key, error: failedTurn.error }
    : failedRun?.error
    ? { key: failedRun.key, error: failedRun.error }
    : undefined;

  const matching = useMemo(() => matchingKeys(thread, filters), [thread, filters]);
  const topRuns = thread.runs.filter(
    (run) =>
      !run.parentRunId &&
      (!filters.run || run.id === filters.run) &&
      (!filters.agent || run.agent === filters.agent) &&
      (!matching || visibleItems(run, matching).length > 0)
  );
  const calls = thread.runs.flatMap((run) => turnsOf(run).flatMap((turn) => turn.toolCalls));
  const filtered = Object.values(filters).some(Boolean);
  const allCollapsed = topRuns.length > 0 && topRuns.every((run) => collapsed.includes(run.id));

  return (
    <div className="flex h-full min-h-0">
      <div className="flex min-w-0 flex-1 flex-col gap-5 overflow-y-auto px-8 py-6">
        <div className="flex flex-wrap items-end justify-between gap-x-10 gap-y-4">
          <div className="flex flex-col gap-1.5">
            <StatusLabel status={thread.status} />
            <h1 className="text-basis font-mono text-lg">{thread.key}</h1>
          </div>
          <div className="flex items-start gap-8">
            <Field label="Runs">{thread.runs.length}</Field>
            <Field label="Turns">{thread.turns}</Field>
            <Field label="Tool calls">{thread.toolCalls}</Field>
            <Field label="Run time">
              <span className="font-mono">{duration(thread.runMs)}</span>
            </Field>
            <Field label="Working time">
              <span className="font-mono">
                {duration(
                  thread.runs
                    .filter((run) => !run.parentRunId)
                    .reduce((total, run) => total + runWorkMs(run), 0)
                )}
              </span>
            </Field>
            <Field label="Started">
              <Time value={new Date(thread.startedAt)} format="relative" />
            </Field>
          </div>
        </div>
        {failure && (
          <div className="border-error bg-error/20 flex items-start justify-between gap-4 rounded-md border px-4 py-3">
            <div className="flex min-w-0 flex-col gap-1">
              <span className="text-error text-sm">This thread failed</span>
              <span className="text-basis line-clamp-3 break-words text-sm">
                {errorSummary(failure.error)}
              </span>
            </div>
            <button
              type="button"
              onClick={() => onSelectFromTimeline(failure.key)}
              className="border-muted bg-canvasBase text-basis hover:bg-canvasSubtle shrink-0 rounded border px-2.5 py-1 text-sm"
            >
              View error
            </button>
          </div>
        )}
        {thread.truncated && (
          <p className="border-subtle text-muted rounded-md border px-4 py-2.5 text-sm">
            This thread is too long to load in full, so only its earliest runs and steps are shown.
            The counts above and the filters below cover what is shown.
          </p>
        )}
        <FilterBar onClear={filtered ? () => setFilters(noFilters) : undefined}>
          <FilterSelect
            label="Run"
            value={filters.run}
            onChange={(run) => set({ run })}
            options={[
              { value: '', label: 'All' },
              ...thread.runs
                .filter((r) => !r.parentRunId)
                .map((r) => ({
                  value: r.id,
                  label: `${r.agent} ${new Date(r.startedAt).toLocaleTimeString([], {
                    hour: '2-digit',
                    minute: '2-digit',
                    second: '2-digit',
                  })}`,
                })),
            ]}
          />
          <FilterSelect
            label="Status"
            value={filters.status}
            onChange={(status) => set({ status })}
            options={[
              { value: '', label: 'All' },
              ...(['COMPLETED', 'FAILED', 'CANCELLED', 'RUNNING'] as const).map((value) => ({
                value,
                label: statusLabel[value],
              })),
            ]}
          />
          <FilterSelect
            label="Agent"
            value={filters.agent}
            onChange={(agent) => set({ agent })}
            options={options(
              'All',
              thread.runs.filter((r) => !r.parentRunId).map((r) => r.agent)
            )}
          />
          <FilterSelect
            label="Tool"
            value={filters.tool}
            onChange={(tool) => set({ tool })}
            options={options(
              'All',
              calls.map((c) => c.name)
            )}
          />
          <FilterSearch
            value={filters.search}
            onChange={(search) => set({ search })}
            placeholder="Search steps and messages"
          />
        </FilterBar>
        <Timeline thread={thread} selected={selected} onSelect={onSelectFromTimeline} />
        <Panel
          title="Conversation"
          flush
          action={
            <button
              type="button"
              className="text-basis hover:underline"
              onClick={() => setCollapsed(allCollapsed ? [] : topRuns.map((run) => run.id))}
            >
              {allCollapsed ? 'Expand all runs' : 'Collapse all runs'}
            </button>
          }
        >
          {topRuns.length === 0 && <EmptyMatches onClear={() => setFilters(noFilters)} />}
          {topRuns.map((run) => (
            <RunCard
              key={run.key}
              run={run}
              thread={thread}
              matching={matching}
              collapsed={collapsed.includes(run.id)}
              onToggle={() =>
                setCollapsed((current) =>
                  current.includes(run.id)
                    ? current.filter((id) => id !== run.id)
                    : [...current, run.id]
                )
              }
              selected={selected}
              onSelect={onSelect}
            />
          ))}
        </Panel>
      </div>
      {item && (
        <DetailsRail
          thread={thread}
          item={item}
          open={panelOpen}
          onOpenChange={setPanelOpen}
          onClose={() => setSelected(undefined)}
          getRunHref={getRunHref}
        />
      )}
    </div>
  );
}
