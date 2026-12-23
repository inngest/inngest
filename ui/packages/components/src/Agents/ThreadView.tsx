import { useEffect, useMemo, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { EmptyMatches, RunCard } from './Conversation';
import { Details, findItem } from './DetailsPanel';
import { Timeline } from './Timeline';
import {
  Button,
  FilterBar,
  FilterSearch,
  FilterSelect,
  Panel,
  focusRing,
  hairline,
} from './primitives';
import {
  StatusLabel,
  errorSummary,
  findFailure,
  matchingKeys,
  noFilters,
  pathTo,
  statusLabel,
  turnsOf,
  visibleItems,
  type Filters,
} from './threadShared';
import type { Thread } from './threadTypes';

function options(label: string, values: string[]) {
  return [{ value: '', label }, ...[...new Set(values)].map((value) => ({ value, label: value }))];
}

type Props = {
  thread: Thread;
  getRunHref: (runId: string) => string;
  getAgentHref?: (functionSlug: string) => string;
  getEventHref?: (eventId: string) => string;
  getThreadHref?: (threadKey: string) => string;
};

export function ThreadView({
  thread,
  getRunHref,
  getAgentHref,
  getEventHref = (id) => `/event?eventID=${encodeURIComponent(id)}`,
  getThreadHref = (key) => `/threads/${encodeURIComponent(key)}`,
}: Props) {
  const [selected, setSelected] = useState<string>();
  const [panelOpen, setPanelOpen] = useState(false);
  const [filters, setFilters] = useState<Filters>(noFilters);
  const [collapsed, setCollapsed] = useState<string[]>([]);
  const [openRows, setOpenRows] = useState<Record<string, boolean>>({});
  // A row to scroll to once it has been drawn.
  const [scrollTo, setScrollTo] = useState<string>();
  const item = findItem(thread, selected);
  const set = (patch: Partial<Filters>) => setFilters((current) => ({ ...current, ...patch }));

  useEffect(() => {
    if (!selected) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && !event.defaultPrevented) setSelected(undefined);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [selected]);

  useEffect(() => {
    if (!scrollTo) return;
    const still = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    document
      .getElementById(scrollTo)
      ?.scrollIntoView({ block: 'center', behavior: still ? 'auto' : 'smooth' });
    setScrollTo(undefined);
  }, [scrollTo]);

  // Selecting opens the panel; clicking the selected item again deselects it.
  const onSelect = (key: string) => {
    if (selected !== key) setPanelOpen(true);
    setSelected(selected === key ? undefined : key);
  };
  // Opens whatever hides `key` in the conversation.
  const reveal = (key: string) => {
    const path = pathTo(thread, key);
    if (!path) return;
    setCollapsed((current) => current.filter((id) => id !== path.runId));
    setOpenRows((current) => ({
      ...current,
      ...Object.fromEntries(path.open.map((row) => [row, true])),
    }));
  };
  const onSelectFromTimeline = (key: string) => {
    setSelected(key);
    setPanelOpen(true);
    reveal(key);
  };

  const failure = findFailure(thread);
  const viewError = (key: string) => {
    setFilters(noFilters);
    setCollapsed([]);
    reveal(key);
    setSelected(key);
    setPanelOpen(true);
    setScrollTo(key);
  };

  const matching = useMemo(() => matchingKeys(thread, filters), [thread, filters]);
  const topRuns = thread.runs.filter(
    (run) =>
      !run.parentRunId &&
      (!filters.run || run.id === filters.run) &&
      (!filters.agent || run.agent === filters.agent) &&
      (!matching || visibleItems(run, matching).length > 0)
  );
  const calls = thread.runs.flatMap((run) => turnsOf(run).flatMap((turn) => turn.toolCalls));
  const allCollapsed = topRuns.length > 0 && topRuns.every((run) => collapsed.includes(run.id));

  return (
    <div className="flex h-full min-h-0">
      <div className="min-w-0 flex-1 overflow-y-auto">
        <div className="mx-auto flex w-full max-w-[1084px] flex-col gap-4 px-4 pb-14 pt-8 xl:px-8">
          <div className="flex min-w-0 flex-col items-start gap-0.5">
            <StatusLabel status={thread.status} />
            <h1 className="text-basis break-all font-mono text-base">{thread.key}</h1>
          </div>
          {failure && (
            <div className="bg-error flex items-center gap-4 rounded-lg border border-[#e5574d] p-4 text-sm dark:border-[#cb2a1d] dark:bg-[#3a1411]">
              <div className="flex min-w-0 flex-1 flex-col gap-2.5">
                <span className="text-error font-medium">This thread failed</span>
                <span className="text-basis line-clamp-3 break-words">
                  {errorSummary(failure.error)}
                </span>
              </div>
              <Button onClick={() => viewError(failure.key)}>View error</Button>
            </div>
          )}
          {thread.truncated && (
            <p className={cn('text-muted rounded-lg border px-4 py-2.5 text-sm', hairline)}>
              This thread is too long to load in full, so only its earliest runs and steps are
              shown. Counts and filters cover what is shown.
            </p>
          )}
          <FilterBar onClear={() => setFilters(noFilters)}>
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
                className={cn('text-basis rounded font-medium', focusRing)}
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
                openRows={openRows}
                setOpenRow={(key, open) => setOpenRows((current) => ({ ...current, [key]: open }))}
                getEventHref={getEventHref}
                getThreadHref={getThreadHref}
              />
            ))}
          </Panel>
        </div>
      </div>
      <Details
        thread={thread}
        item={item}
        open={panelOpen}
        onOpenChange={setPanelOpen}
        getRunHref={getRunHref}
        getAgentHref={getAgentHref}
        getEventHref={getEventHref}
        getThreadHref={getThreadHref}
      />
    </div>
  );
}
