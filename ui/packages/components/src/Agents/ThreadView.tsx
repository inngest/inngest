import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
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
  historyKey,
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

// The focusable part of the row, card or heading that selects `key`.
function selector(key: string): HTMLElement | null | undefined {
  const row = document.getElementById(key);
  return row?.matches('[aria-pressed]') ? row : row?.querySelector<HTMLElement>('[aria-pressed]');
}

const reducedMotion = () => window.matchMedia('(prefers-reduced-motion: reduce)').matches;

type View = {
  selected?: string;
  panelOpen: boolean;
  filters: Filters;
  collapsed: string[];
  openRows: Record<string, boolean>;
  scrollTop: number;
};

// What the reader had open, per history entry, so Back returns to it.
const views = new Map<string, View>();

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
  const [entry] = useState(() => historyKey(thread.key));
  const [saved] = useState(() => (entry ? views.get(entry) : undefined));
  const [selected, setSelected] = useState(saved?.selected);
  const [panelOpen, setPanelOpen] = useState(saved?.panelOpen ?? false);
  const [filters, setFilters] = useState<Filters>(saved?.filters ?? noFilters);
  const [collapsed, setCollapsed] = useState<string[]>(saved?.collapsed ?? []);
  const [openRows, setOpenRows] = useState<Record<string, boolean>>(saved?.openRows ?? {});
  const scroller = useRef<HTMLDivElement>(null);
  const scrollTop = useRef(saved?.scrollTop ?? 0);
  // Where something on screen was before the panel changed the column's width.
  const anchor = useRef<{ element: Element; top: number }>();
  // A row to scroll to once it has been drawn.
  const [scrollTo, setScrollTo] = useState<string>();
  const drawn = useRef(false);
  const item = findItem(thread, selected);
  const set = (patch: Partial<Filters>) => setFilters((current) => ({ ...current, ...patch }));

  useEffect(() => {
    if (!selected) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || event.defaultPrevented) return;
      // The panel's controls go with the selection: hand focus back to the row.
      if (document.activeElement?.closest('aside')) selector(selected)?.focus();
      setSelected(undefined);
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [selected]);

  useEffect(() => {
    drawn.current = true;
  }, []);

  // A failure that arrives while watching opens into place rather than shoving
  // the page down. Scroll anchoring holds a reader who is further down.
  const openIn = useCallback((element: HTMLDivElement | null) => {
    if (!element || !drawn.current || reducedMotion()) return;
    element.animate(
      [
        { height: 0, marginTop: '-16px', opacity: 0 },
        { height: `${element.offsetHeight}px`, marginTop: 0, opacity: 1 },
      ],
      { duration: 240, easing: 'cubic-bezier(0.2, 0.8, 0.2, 1)' }
    );
  }, []);

  useEffect(() => {
    if (!scrollTo) return;
    // Focus goes along, or the next Tab throws the reader back to the button.
    selector(scrollTo)?.focus({ preventScroll: true });
    document
      .getElementById(scrollTo)
      ?.scrollIntoView({ block: 'center', behavior: reducedMotion() ? 'auto' : 'smooth' });
    setScrollTo(undefined);
  }, [scrollTo]);

  useEffect(() => {
    if (!entry) return;
    views.set(entry, {
      selected,
      panelOpen,
      filters,
      collapsed,
      openRows,
      scrollTop: scrollTop.current,
    });
  }, [entry, selected, panelOpen, filters, collapsed, openRows]);
  useLayoutEffect(() => {
    const element = scroller.current;
    if (element) element.scrollTop = scrollTop.current;
  }, []);

  // Opening or closing the panel reflows the column: keep `key`, or else the
  // first thing on screen, where it is.
  const holdPlace = (key?: string) => {
    const column = scroller.current;
    if (!column) return;
    const view = column.getBoundingClientRect();
    const onScreen = (e: Element) => {
      const { top } = e.getBoundingClientRect();
      return top >= view.top && top < view.bottom;
    };
    const named = key ? document.getElementById(key) : null;
    const element =
      named && onScreen(named) ? named : [...column.querySelectorAll('[id]')].find(onScreen);
    anchor.current = element ? { element, top: element.getBoundingClientRect().top } : undefined;
  };
  useLayoutEffect(() => {
    const held = anchor.current;
    anchor.current = undefined;
    if (!held || !scroller.current) return;
    scroller.current.scrollTop += held.element.getBoundingClientRect().top - held.top;
  }, [panelOpen]);

  // Selecting opens the panel; clicking the selected item again deselects it.
  const onSelect = (key: string) => {
    if (selected !== key && !panelOpen) holdPlace(key);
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
      <div
        ref={scroller}
        onScroll={(event) => {
          scrollTop.current = event.currentTarget.scrollTop;
          const view = entry ? views.get(entry) : undefined;
          if (view) view.scrollTop = scrollTop.current;
        }}
        className="min-w-0 flex-1 overflow-y-auto"
      >
        <div className="mx-auto flex w-full max-w-[1084px] flex-col gap-4 px-4 pb-14 pt-8 xl:px-8">
          <div className="flex min-w-0 flex-col items-start gap-0.5">
            <StatusLabel status={thread.status} />
            <h1 className="text-basis break-all font-mono text-base">{thread.key}</h1>
          </div>
          {failure && (
            <div ref={openIn} className="shrink-0 overflow-hidden">
              <div className="bg-error flex items-center gap-4 rounded-lg border border-[#e5574d] p-4 text-sm dark:border-[#cb2a1d] dark:bg-[#3a1411]">
                <div className="flex min-w-0 flex-1 flex-col gap-2.5">
                  <span className="text-error font-medium">This thread failed</span>
                  <span className="text-basis line-clamp-3 break-words">
                    {errorSummary(failure.error)}
                  </span>
                </div>
                <Button onClick={() => viewError(failure.key)}>View error</Button>
              </div>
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
          <Timeline thread={thread} selected={selected} onSelect={onSelect} />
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
        onOpenChange={(open) => {
          holdPlace(selected);
          setPanelOpen(open);
        }}
        getRunHref={getRunHref}
        getAgentHref={getAgentHref}
        getEventHref={getEventHref}
        getThreadHref={getThreadHref}
      />
    </div>
  );
}
