import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';

import { AgentMap } from './AgentMap';
import { EmptyMatches, GapRow, RunCard, type Reachable } from './Conversation';
import { Details, findItem } from './DetailsPanel';
import { Timeline } from './Timeline';
import type { MapTool } from './agentMapTypes';
import { runChain, type TimelineView } from './buildThread';
import {
  Button,
  FilterBar,
  FilterSearch,
  FilterSelect,
  Panel,
  focusRing,
  hairline,
  linkClass,
} from './primitives';
import { rangeOf, scopeOf } from './scope';
import { hasAgentMap, threadAgentMap } from './threadAgentMap';
import {
  StatusLabel,
  callName,
  errorSummary,
  findFailure,
  helperName,
  historyKey,
  matchingKeys,
  noFilters,
  pathTo,
  statusLabel,
  turnOutcome,
  turnsOf,
  withGaps,
  type Filters,
} from './threadShared';
import type { Thread } from './threadTypes';
import { useLiveTimeline } from './useLiveTimeline';

function options(label: string, values: string[]) {
  return [{ value: '', label }, ...[...new Set(values)].map((value) => ({ value, label: value }))];
}

// The focusable part of the row, card or heading that selects `key`.
function selector(key: string): HTMLElement | null | undefined {
  const row = document.getElementById(key);
  if (row?.matches('[aria-pressed]')) return row;
  const inside = row?.querySelector<HTMLElement>('[aria-pressed]');
  // A message's button follows the line that carries its key.
  return inside ?? (row?.nextElementSibling as HTMLElement | null | undefined);
}

const reducedMotion = () => window.matchMedia('(prefers-reduced-motion: reduce)').matches;

type View = {
  selected?: string;
  panelOpen: boolean;
  filters: Filters;
  collapsed: string[];
  openRows: Record<string, boolean>;
  timeline: TimelineView;
  zoomed?: { id: string; rows: Record<string, boolean> };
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
  const timeline = useLiveTimeline(thread, saved?.timeline);
  const { controller, plan, trail } = timeline;
  const { view } = timeline.chrome;
  const scope = useMemo(() => scopeOf(thread, plan, view), [thread, plan, view]);
  // Rows opened and closed while zoomed, so that zooming out finds the
  // conversation as it was left.
  const [zoomed, setZoomed] = useState(saved?.zoomed);
  const zoomedRows = zoomed && zoomed.id === scope?.id ? zoomed.rows : {};
  const scroller = useRef<HTMLDivElement>(null);
  const toggleAllButton = useRef<HTMLButtonElement>(null);
  const scrollTop = useRef(saved?.scrollTop ?? 0);
  // Where something on screen was before the panel changed the column's width.
  const anchor = useRef<{ element: Element; top: number }>();
  // A row to scroll to once it has been drawn.
  const [scrollTo, setScrollTo] = useState<string>();
  const drawn = useRef(false);
  const item = findItem(thread, selected);
  const set = (patch: Partial<Filters>) => setFilters((current) => ({ ...current, ...patch }));

  // Zooming to something picks it out, and zooming away lets go of it, unless
  // the reader has selected something else since.
  const focus = scope?.focus;
  const lastFocus = useRef(focus);
  useEffect(() => {
    const was = lastFocus.current;
    if (was === focus) return;
    // Zoomed out from it a little, it is still the thing being looked at.
    if (!focus && was && scope?.keys.has(was.replace(/:attempt:\d+$/, ''))) return;
    lastFocus.current = focus;
    setSelected((current) => focus ?? (current === was ? undefined : current));
  }, [focus, scope]);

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
    const row = document.getElementById(scrollTo);
    const column = scroller.current?.getBoundingClientRect();
    const at = row?.getBoundingClientRect();
    if (row && column && at && (at.top < column.top || at.bottom > column.bottom)) {
      row.scrollIntoView({ block: 'center', behavior: reducedMotion() ? 'auto' : 'smooth' });
    }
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
      zoomed,
      timeline: view,
      scrollTop: scrollTop.current,
    });
  }, [entry, selected, panelOpen, filters, collapsed, openRows, zoomed, view]);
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
    // Or the slack below puts it back.
    scrollTop.current = scroller.current.scrollTop;
  }, [panelOpen]);

  // Selecting opens the panel; clicking the selected item again deselects it.
  const onSelect = (key: string) => {
    if (selected !== key && !panelOpen) holdPlace(key);
    if (selected !== key) setPanelOpen(true);
    setSelected(selected === key ? undefined : key);
  };
  // Opens whatever hides `key` in the conversation, for once it is zoomed out.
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
    // Or what was closed on an earlier visit to this zoom would hide it again.
    setZoomed(undefined);
    reveal(key);
    // An attempt's block is numbered as its key is; a turn has none, so its run does.
    const id = key.replace(/:attempt:(\d+)$/, ':$1');
    const block = plan.blocks.find((b) => b.id === id || b.id === `${id}:0`);
    const run = thread.runs.find((r) => r.key === key || r.items.some((i) => i.key === key));
    const to = block
      ? ({ type: 'block', id: block.id } as const)
      : run && ({ type: 'run', id: run.id } as const);
    if (to) {
      // The zoom is not to pick its own subject: a failed turn has no bar.
      lastFocus.current = scopeOf(thread, plan, { mode: 'item', item: to })?.focus;
      if (to.type === 'block') controller.zoomBlock(to.id);
      else controller.zoomRun(to.id);
    }
    setSelected(key);
    setPanelOpen(true);
    setScrollTo(key);
  };

  // A page that gets shorter would pull the timeline from under the pointer that
  // has just zoomed it. So it keeps room for where it is scrolled to, no further,
  // and gives that up as it is scrolled back.
  const page = useRef<HTMLDivElement>(null);
  const slack = useRef<HTMLDivElement>(null);
  const pageHeight = useRef(0);
  const takeUpSlack = () => {
    if (!scroller.current || !page.current || !slack.current) return;
    const spare = scrollTop.current + scroller.current.clientHeight - page.current.offsetHeight;
    slack.current.style.height = `${Math.max(spare, 0)}px`;
    pageHeight.current = page.current.offsetHeight;
  };
  const holdScroll = () => {
    const column = scroller.current;
    // A page getting shorter only ever cuts a reader off at its new end. Any
    // other move is theirs, or the browser keeping what they read in place.
    if (
      column &&
      (column.scrollTop > scrollTop.current ||
        column.scrollTop < column.scrollHeight - column.clientHeight - 1)
    ) {
      scrollTop.current = column.scrollTop;
    }
    const at = scrollTop.current;
    takeUpSlack();
    if (column && column.scrollTop !== at) column.scrollTop = at;
  };
  useLayoutEffect(holdScroll);
  // The map's height eases into place after the page has been drawn.
  useEffect(() => {
    if (!page.current) return;
    const observer = new ResizeObserver(holdScroll);
    observer.observe(page.current);
    return () => observer.disconnect();
  }, []);

  const matching = useMemo(
    () => matchingKeys(thread, filters, scope?.keys),
    [thread, filters, scope]
  );
  // The timeline shows its own zoom, so there only the filters dim anything.
  const passing = useMemo(() => {
    const keys = matchingKeys(thread, filters);
    if (!filters.agent) return keys;
    const led = thread.runs.filter(
      (run) => runChain(thread.runs, run.id)[0]?.agent === filters.agent
    );
    const all = led.flatMap((run) => [
      run.key,
      ...turnsOf(run).flatMap((turn) => turn.toolCalls.map((call) => call.key)),
    ]);
    return new Set(keys ? all.filter((key) => keys.has(key)) : all);
  }, [thread, filters]);
  // Left out altogether only for a thread that never used a helper or a tool.
  const mapped = useMemo(() => hasAgentMap(threadAgentMap(thread)), [thread]);
  const agentMap = useMemo(
    () =>
      threadAgentMap(
        thread,
        matching,
        filters.agent,
        getAgentHref ?? ((slug) => `/agents/${encodeURIComponent(slug)}`)
      ),
    [thread, matching, filters.agent, getAgentHref]
  );
  // Like `reveal`, but for the rows as they are while zoomed too.
  const show = (key: string) => {
    const path = pathTo(thread, key);
    if (!path) return;
    if (!scope) return reveal(key);
    const rows = Object.fromEntries(path.open.map((row) => [row, true]));
    setZoomed({ id: scope.id, rows: { ...zoomedRows, [path.runId]: true, ...rows } });
  };
  // Picks a tool's calls one after another, the failed ones first, then none.
  const pickTool = ({ keys = [] }: MapTool) => {
    const next = keys[keys.indexOf(selected?.replace(/:attempt:\d+$/, '') ?? '') + 1];
    if (next) {
      // The map is what was clicked, so it is what has to stay put.
      const map = document.getElementById('agent-map');
      if (!panelOpen && map)
        anchor.current = { element: map, top: map.getBoundingClientRect().top };
      show(next);
      setPanelOpen(true);
    }
    setSelected(next);
  };
  const filterTool = ({ name, keys = [] }: MapTool) =>
    filters.tool === name
      ? { label: 'Show all tools', run: () => set({ tool: '' }) }
      : {
          label: 'Show calls',
          run: () => {
            set({ tool: name });
            if (keys[0]) show(keys[0]);
          },
        };
  const shownRun = trail?.run.id ?? (view.mode === 'item' ? view.item.id : '');
  // Zooms out until all of `items` is on screen too.
  const reach = (items: Reachable[]) => {
    if (!scope) return;
    const spans = items.map((entry) => {
      if (entry.kind === 'message') return { startedAt: entry.at, endedAt: entry.at };
      if (entry.kind !== 'turn') return entry;
      return { ...entry, endedAt: entry.startedAt + turnOutcome(thread, entry).ms };
    });
    controller.zoomRange(rangeOf(plan, spans, Date.now(), scope.range));
    // The button may go with the gap, so focus moves to what it brought back.
    if (items[0]) setScrollTo(items[0].key);
  };
  const gaps = {
    passing,
    filtered: Boolean(filters.tool || filters.status || filters.search),
    onReach: reach,
    onClearFilters: (item: Reachable) => {
      // Or the rows the filters had opened would close, some over what was asked for.
      const kept = Object.fromEntries([...(matching ?? [])].map((key) => [key, true]));
      if (!scope) setOpenRows((current) => ({ ...kept, ...current }));
      setFilters(noFilters);
      show(item.key);
      setScrollTo(item.key);
    },
  };
  const showAll = () => {
    setFilters(noFilters);
    controller.reset();
  };
  const rootRuns = thread.runs.filter((run) => !run.parentRunId);
  const topRuns = rootRuns.filter(
    (run) => (!filters.agent || run.agent === filters.agent) && (!matching || matching.has(run.key))
  );
  const calls = thread.runs.flatMap((run) => turnsOf(run).flatMap((turn) => turn.toolCalls));
  const isCollapsed = (id: string) => (scope ? zoomedRows[id] === false : collapsed.includes(id));
  const setRow = (key: string, open: boolean) => {
    if (scope) setZoomed({ id: scope.id, rows: { ...zoomedRows, [key]: open } });
    else setOpenRows((current) => ({ ...current, [key]: open }));
  };
  const allCollapsed = topRuns.length > 0 && topRuns.every((run) => isCollapsed(run.id));
  const toggleAll = () => {
    if (!scope) return setCollapsed(allCollapsed ? [] : topRuns.map((run) => run.id));
    const runs = Object.fromEntries(topRuns.map((run) => [run.id, allCollapsed]));
    setZoomed({ id: scope.id, rows: { ...zoomedRows, ...runs } });
  };

  return (
    <div className="flex h-full min-h-0">
      <div
        ref={scroller}
        onScroll={(event) => {
          // Shorter since last seen: the browser moved it, not the reader.
          const shrunk = (page.current?.offsetHeight ?? 0) < pageHeight.current;
          if (shrunk && event.currentTarget.scrollTop < scrollTop.current) return holdScroll();
          scrollTop.current = event.currentTarget.scrollTop;
          const view = entry ? views.get(entry) : undefined;
          if (view) view.scrollTop = scrollTop.current;
          takeUpSlack();
        }}
        className="min-w-0 flex-1 overflow-y-auto"
      >
        <div
          ref={page}
          className="mx-auto flex w-full max-w-[1084px] flex-col gap-4 px-4 pb-14 pt-8 xl:px-8"
        >
          <div className="flex min-w-0 flex-col items-start gap-0.5">
            <StatusLabel status={thread.status} />
            <h1 className="text-basis break-all font-mono text-base">
              {helperName(thread.key) ?? thread.key}
            </h1>
          </div>
          {failure && (
            <div ref={openIn} className="shrink-0 overflow-hidden">
              <div className="bg-error flex flex-wrap items-center gap-4 rounded-lg border border-[#e5574d] p-4 text-sm dark:border-[#cb2a1d] dark:bg-[#3a1411]">
                <div className="flex min-w-40 flex-1 flex-col gap-2.5">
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
          <FilterBar onClear={showAll}>
            <FilterSelect
              label="Run"
              value={shownRun}
              onChange={(run) => (run ? controller.zoomRun(run) : controller.reset())}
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
              options={options('All', calls.map(callName))}
            />
            <FilterSearch
              value={filters.search}
              onChange={(search) => set({ search })}
              placeholder="Search steps and messages"
            />
          </FilterBar>
          <Timeline thread={thread} selected={selected} timeline={timeline} matching={passing} />
          {mapped && (
            <AgentMap
              id="agent-map"
              data={agentMap}
              selected={selected}
              onPickTool={pickTool}
              toolAction={filterTool}
            />
          )}
          <Panel
            title={
              <span className="flex min-w-0 flex-wrap items-baseline gap-x-2.5">
                Conversation
                {scope && (
                  <span className="text-muted flex min-w-0 items-baseline gap-2 text-xs font-normal">
                    <span className="min-w-0 truncate">
                      Only <span className="text-basis font-mono">{scope.label}</span>
                    </span>
                    <button
                      type="button"
                      onClick={() => {
                        controller.reset();
                        // This goes with the zoom.
                        toggleAllButton.current?.focus({ preventScroll: true });
                      }}
                      className={cn('shrink-0', linkClass, focusRing)}
                    >
                      Show all
                    </button>
                  </span>
                )}
              </span>
            }
            flush
            action={
              <button
                ref={toggleAllButton}
                type="button"
                className={cn(
                  'text-basis shrink-0 whitespace-nowrap rounded font-medium',
                  focusRing
                )}
                onClick={toggleAll}
              >
                {allCollapsed ? 'Expand all runs' : 'Collapse all runs'}
              </button>
            }
          >
            {topRuns.length === 0 && (
              <EmptyMatches
                onClear={() => {
                  showAll();
                  // These buttons go with the empty state.
                  toggleAllButton.current?.focus({ preventScroll: true });
                }}
                onZoomOut={
                  scope && passing?.size
                    ? () => {
                        controller.reset();
                        toggleAllButton.current?.focus({ preventScroll: true });
                      }
                    : undefined
                }
              />
            )}
            {topRuns.length > 0 &&
              withGaps(rootRuns, (run) => topRuns.includes(run)).map((entry, index) => {
                if ('hidden' in entry) {
                  return (
                    <GapRow
                      key={`${entry.where}:${index}`}
                      gap={entry}
                      unit="run"
                      rows={gaps}
                      className="ml-4"
                    />
                  );
                }
                const run = entry.item;
                return (
                  <RunCard
                    key={run.key}
                    run={run}
                    thread={thread}
                    matching={matching}
                    scope={scope}
                    {...gaps}
                    collapsed={isCollapsed(run.id)}
                    onToggle={() =>
                      scope
                        ? setRow(run.id, isCollapsed(run.id))
                        : setCollapsed((current) =>
                            current.includes(run.id)
                              ? current.filter((id) => id !== run.id)
                              : [...current, run.id]
                          )
                    }
                    selected={selected}
                    onSelect={onSelect}
                    openRows={scope ? zoomedRows : openRows}
                    setOpenRow={setRow}
                    getEventHref={getEventHref}
                    getThreadHref={getThreadHref}
                  />
                );
              })}
          </Panel>
        </div>
        <div ref={slack} />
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
