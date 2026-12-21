import { useEffect, useMemo, useState } from 'react';
import { StatusDot } from '@inngest/components/Status/StatusDot';
import { getStatusTextClass } from '@inngest/components/Status/statusClasses';
import { Time } from '@inngest/components/Time';
import { Tooltip, TooltipContent, TooltipTrigger } from '@inngest/components/Tooltip';
import { cn } from '@inngest/components/utils/classNames';
import { RiArrowDownSLine, RiArrowRightSLine, RiHammerLine } from '@remixicon/react';

import { ThreadChat } from './ThreadChat';
import { type TimelineBlock } from './buildThread';
import {
  Field,
  FilterBar,
  FilterSearch,
  FilterSelect,
  IconBox,
  Panel,
  PanelCard,
  duration,
} from './primitives';
import {
  ErrorText,
  JsonLine,
  StatusLabel,
  Working,
  errorSummary,
  runWorkMs,
  splitError,
  statusLabel,
  summary,
  turnsOf,
} from './threadParts';
import type {
  ItemStatus,
  Thread,
  ThreadItem,
  ThreadMessage,
  ThreadRun,
  ThreadToolCall,
  ThreadTurn,
} from './threadTypes';
import { useLiveTimeline } from './useLiveTimeline';

type Selection = { selected: string | undefined; onSelect: (key: string) => void };

type Filters = { run: string; status: string; agent: string; tool: string; search: string };
const noFilters: Filters = { run: '', status: '', agent: '', tool: '', search: '' };

/* Timeline */

const ROW = 28;
const BAR = ROW - 6;

function blockClass(block: TimelineBlock): string {
  if (block.tone === 'failed') return 'border-error text-error bg-canvasBase border';
  if (block.tone === 'running') {
    return block.live
      ? 'bg-status-running text-onContrast animate-pulse'
      : 'border-status-running text-status-running bg-canvasBase border';
  }
  return 'border-muted bg-canvasSubtle text-basis border';
}

const ticks = [0, 0.25, 0.5, 0.75, 1];

// Blocks grow in a row at a time when the timeline first draws. Where they
// sit after that is eased frame by frame in useLiveTimeline; only the move
// between rows is left to CSS.
const timelineMotion = `
@keyframes agents-block-in { from { opacity: 0; transform: scaleX(0.5); } }
.agents-block { transform-origin: left center; transition: top 320ms cubic-bezier(0.2, 0.8, 0.2, 1), height 320ms cubic-bezier(0.2, 0.8, 0.2, 1); }
.agents-block-in { animation: agents-block-in 420ms cubic-bezier(0.2, 0.8, 0.2, 1) both; }
.agents-rows { transition: height 320ms cubic-bezier(0.2, 0.8, 0.2, 1); }
@media (prefers-reduced-motion: reduce) { .agents-block, .agents-block-in, .agents-rows { transition: none; animation: none; } }
`;

function Timeline({
  thread,
  selected,
  onSelect,
  onBlock,
}: { thread: Thread; onBlock?: (block: TimelineBlock) => void } & Selection) {
  const timeline = useLiveTimeline(thread);
  const [entering, setEntering] = useState(true);
  useEffect(() => {
    const timer = setTimeout(() => setEntering(false), 1400);
    return () => clearTimeout(timer);
  }, []);

  return (
    <Panel title="Timeline" action="Working time only - waits between steps are not drawn">
      <div className="px-4 pb-4 pt-3">
        <style>{timelineMotion}</style>
        <div className="text-muted relative mb-1 h-4 font-mono text-[11px]">
          {ticks.map((tick) => (
            <span
              key={tick}
              className={cn(
                'absolute',
                tick === 1 ? '-translate-x-full' : tick > 0 && '-translate-x-1/2'
              )}
              style={{ left: `${tick * 100}%` }}
            >
              {duration(timeline.workMs * tick)}
            </span>
          ))}
        </div>
        <div className="agents-rows relative" style={{ height: Math.max(timeline.rows, 1) * ROW }}>
          {ticks.map((tick) => (
            <span
              key={tick}
              className="border-subtle absolute bottom-0 top-0 border-l"
              style={{ left: `${tick * 100}%` }}
            />
          ))}
          {timeline.blocks.map((block) => {
            const thread = block.kind === 'agent';
            return (
              <Tooltip key={block.id}>
                <TooltipTrigger asChild>
                  <button
                    type="button"
                    aria-label={block.label}
                    data-block={block.id}
                    onClick={() => (onBlock ? onBlock(block) : onSelect(block.key))}
                    style={{
                      animationDelay: entering ? `${80 + block.depth * 110}ms` : undefined,
                      left: `${block.left * 100}%`,
                      width: `calc(${block.width * 100}% - 2px)`,
                      top: block.depth * ROW,
                      height: BAR,
                      zIndex: thread ? 0 : 1,
                    }}
                    className={cn(
                      entering && 'agents-block-in',
                      'agents-block absolute min-w-[3px] font-mono text-[11px]',
                      thread
                        ? 'flex items-center'
                        : 'flex items-center justify-between gap-2 overflow-hidden rounded-sm',
                      !thread && blockClass(block),
                      !thread && selected === block.key && 'ring-contrast ring-1'
                    )}
                  >
                    {thread ? (
                      // The line a thread's turns hang on, showing through
                      // wherever it was waiting.
                      <span
                        className={cn(
                          'w-full border-t border-dashed',
                          block.tone === 'running' ? 'border-status-running' : 'border-muted'
                        )}
                      />
                    ) : (
                      <span className="flex min-w-0 items-center gap-1 pl-1.5">
                        {/* The agent's name gives way before the turn number does. */}
                        {block.label.includes(' ') && !block.live && (
                          <span className="truncate">
                            {block.label.slice(0, block.label.lastIndexOf(' '))}
                          </span>
                        )}
                        <span className={cn(block.live ? 'truncate' : 'shrink-0')}>
                          {block.live
                            ? block.label
                            : block.label.slice(block.label.lastIndexOf(' ') + 1)}
                        </span>
                        {block.tools && (
                          <span
                            className={cn(
                              'flex shrink-0 items-center gap-0.5',
                              block.toolTone === 'failed'
                                ? 'text-error'
                                : block.toolTone === 'retried'
                                ? 'text-warning'
                                : 'text-muted'
                            )}
                          >
                            <RiHammerLine className="h-3 w-3" />
                            {block.tools > 1 && block.tools}
                          </span>
                        )}
                      </span>
                    )}
                  </button>
                </TooltipTrigger>
                <TooltipContent className="text-xs">
                  <span className="font-mono">{block.label}</span>
                  {thread
                    ? ' · thread'
                    : block.kind === 'model' && !block.live
                    ? ' · turn'
                    : ''} · {duration(block.durationMs)}
                  {block.tools && ` · ${block.tools} tool ${block.tools === 1 ? 'call' : 'calls'}`}
                  {block.toolTone === 'retried' && ', retried'}
                  {block.toolTone === 'failed' && ', failed'}
                  {block.live && ' · in progress'}
                  {block.tone === 'failed' && ' · failed'}
                </TooltipContent>
              </Tooltip>
            );
          })}
        </div>
      </div>
    </Panel>
  );
}

/* Conversation */

function ToolRow({
  call,
  thread,
  filters,
  selected,
  onSelect,
}: { call: ThreadToolCall; thread: Thread; filters: Filters } & Selection) {
  const children = thread.runs.filter((run) => call.childRunIds.includes(run.id));
  const expandable = children.length > 0 || call.attempts.length > 1;
  const [open, setOpen] = useState(true);
  const failed = call.status === 'FAILED';
  // For a started agent, the time its runs spent working, as the timeline shows.
  const workMs =
    children.length > 0 ? children.reduce((total, run) => total + runWorkMs(run), 0) : call.workMs;
  const name = call.agentAddress ? call.agentAddress.split('/').pop() ?? call.name : call.name;

  return (
    <div id={call.key} className="border-subtle border-t first:border-t-0">
      <div
        className={cn(
          'hover:bg-canvasSubtle flex items-center gap-3 rounded px-2 py-1.5',
          selected === call.key && 'bg-canvasSubtle'
        )}
      >
        <button
          type="button"
          onClick={() => onSelect(call.key)}
          className="flex min-w-0 flex-1 items-center gap-3 text-left"
        >
          <StatusDot status={call.status} size="small" />
          <IconBox kind={call.agentAddress ? 'agent' : 'tool'} size="small" failed={failed} />
          <span
            className={cn(
              'w-40 shrink-0 truncate font-mono text-sm',
              failed ? 'text-error' : 'text-basis'
            )}
          >
            {name}
          </span>
          <span className="text-subtle min-w-0 flex-1 truncate text-sm">{summary(call)}</span>
          <span className="text-muted shrink-0 font-mono text-xs">{duration(workMs)}</span>
        </button>
        {expandable ? (
          <button
            type="button"
            aria-label={open ? 'Collapse' : 'Expand'}
            onClick={() => setOpen(!open)}
            className="text-muted hover:text-basis"
          >
            {open ? (
              <RiArrowDownSLine className="h-4 w-4" />
            ) : (
              <RiArrowRightSLine className="h-4 w-4" />
            )}
          </button>
        ) : (
          <span className="w-4" />
        )}
      </div>
      {expandable && open && (
        <div className={cn('mb-1 ml-3 border-l-2 pl-4', failed ? 'border-error' : 'border-subtle')}>
          {call.attempts.length > 1 &&
            call.attempts.map((attempt) => (
              <div key={attempt.attempt} className="flex items-center gap-3 px-2 py-1">
                <StatusDot status={attempt.status} size="small" />
                <span className="text-basis w-40 shrink-0 text-sm">
                  Attempt {attempt.attempt + 1}
                </span>
                <span className="text-subtle min-w-0 flex-1 truncate text-sm">
                  {attempt.error ?? statusLabel[attempt.status]}
                </span>
                <span className="text-muted shrink-0 font-mono text-xs">
                  {duration(attempt.endedAt - attempt.startedAt)}
                </span>
                <span className="w-4" />
              </div>
            ))}
          {children.map((run) => (
            <div key={run.key} id={run.key}>
              {visibleTurns(run, filters).map((turn) => (
                <div key={turn.key}>
                  {turn.text && (
                    <p className="text-basis whitespace-pre-wrap px-2 py-1.5 text-sm">
                      {turn.text}
                    </p>
                  )}
                  {turn.error && <ErrorText error={turn.error} className="px-2 py-1.5" />}
                  {turn.toolCalls.map((nested) => (
                    <ToolRow
                      key={nested.key}
                      call={nested}
                      thread={thread}
                      filters={filters}
                      selected={selected}
                      onSelect={onSelect}
                    />
                  ))}
                </div>
              ))}
              {run.status === 'RUNNING' && <Working />}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

function EmptyMatches({ onClear }: { onClear: () => void }) {
  return (
    <div className="bg-canvasBase text-muted flex flex-col items-center gap-2 rounded-md py-10 text-sm">
      Nothing matches these filters.
      <button type="button" onClick={onClear} className="text-link hover:underline">
        Clear filters
      </button>
    </div>
  );
}

function Rail({
  icon,
  last,
  children,
}: {
  icon: React.ReactNode;
  last: boolean;
  children: React.ReactNode;
}) {
  return (
    <div className="flex gap-3">
      <div className="flex flex-col items-center">
        {icon}
        {!last && <span className="border-subtle mt-1 flex-1 border-l" />}
      </div>
      <div className="min-w-0 flex-1 pb-5">{children}</div>
    </div>
  );
}

function matches(text: string, search: string): boolean {
  return text.toLowerCase().includes(search.toLowerCase());
}

function callVisible(call: ThreadToolCall, filters: Filters): boolean {
  if (filters.tool && call.name !== filters.tool) return false;
  if (filters.status && call.status !== filters.status) return false;
  if (
    filters.search &&
    !matches(`${call.name} ${summary(call)} ${JSON.stringify(call.input ?? '')}`, filters.search)
  )
    return false;
  return true;
}

// The turns of a run that pass the filters, each with only its matching calls.
function visibleTurns(run: ThreadRun, filters: Filters): ThreadTurn[] {
  const narrowed = Boolean(filters.tool || filters.status || filters.search);
  if (!narrowed) return turnsOf(run);
  return turnsOf(run).flatMap((turn) => {
    const toolCalls = turn.toolCalls.filter((call) => callVisible(call, filters));
    const self =
      !filters.tool &&
      (!filters.status || turn.status === filters.status) &&
      (!filters.search || matches(`${turn.text} ${turn.error ?? ''}`, filters.search));
    if (!self && toolCalls.length === 0) return [];
    return [{ ...turn, text: self ? turn.text : '', toolCalls }];
  });
}

// The messages and turns of a run that the filters leave in, in order.
function visibleItems(run: ThreadRun, filters: Filters): Array<ThreadMessage | ThreadTurn> {
  const narrowed = Boolean(filters.tool || filters.status || filters.search);
  const turns = visibleTurns(run, filters);
  const messages = run.items.filter(
    (item): item is ThreadMessage =>
      item.kind === 'message' &&
      (!narrowed ||
        Boolean(
          filters.search && !filters.tool && !filters.status && matches(item.text, filters.search)
        ))
  );
  return [...messages, ...turns].sort(
    (a, b) =>
      (a.kind === 'message' ? a.at : a.startedAt) - (b.kind === 'message' ? b.at : b.startedAt)
  );
}

function RunCard({
  run,
  thread,
  filters,
  collapsed,
  onToggle,
  selected,
  onSelect,
}: {
  run: ThreadRun;
  thread: Thread;
  filters: Filters;
  collapsed: boolean;
  onToggle: () => void;
} & Selection) {
  const items = visibleItems(run, filters);
  const first = run.items.find((item): item is ThreadMessage => item.kind === 'message');

  return (
    <PanelCard>
      <div
        id={run.key}
        className={cn(
          'flex flex-wrap items-center gap-x-3 gap-y-2 px-4 py-3',
          selected === run.key && 'bg-canvasSubtle'
        )}
      >
        <button
          type="button"
          aria-label={collapsed ? 'Expand run' : 'Collapse run'}
          onClick={onToggle}
          className="text-muted hover:text-basis"
        >
          {collapsed ? (
            <RiArrowRightSLine className="h-4 w-4" />
          ) : (
            <RiArrowDownSLine className="h-4 w-4" />
          )}
        </button>
        <button
          type="button"
          onClick={() => onSelect(run.key)}
          className="flex min-w-[12rem] flex-1 items-center gap-3 text-left"
        >
          <StatusLabel status={run.status} />
          <span className="text-basis truncate font-mono text-sm">{run.id}</span>
        </button>
        <div className="flex shrink-0 items-start gap-8">
          {first && (
            <Field label="Triggered by">
              <span className="font-mono">{first.from}</span>
            </Field>
          )}
          <Field label="Started">
            <Time value={new Date(run.startedAt)} format="relative" copyable={false} />
          </Field>
          <Field label="Turns">{turnsOf(run).length}</Field>
          <Field label="Duration">
            <span className="font-mono">{duration(run.endedAt - run.startedAt)}</span>
          </Field>
        </div>
      </div>
      {!collapsed && (
        <div className="border-subtle border-t px-4 pt-5">
          {items.map((item, index) => {
            const last = index === items.length - 1 && !run.error && run.status !== 'RUNNING';
            return item.kind === 'message' ? (
              <Rail key={item.key} last={last} icon={<IconBox kind="user" />}>
                <div id={item.key} className="text-muted flex h-6 items-center font-mono text-xs">
                  {item.from}
                </div>
                <button
                  type="button"
                  onClick={() => onSelect(item.key)}
                  className={cn(
                    'bg-canvasSubtle hover:bg-canvasMuted text-basis mt-1 max-w-full whitespace-pre-wrap rounded-md px-3 py-2 text-left text-sm',
                    selected === item.key && 'bg-canvasMuted'
                  )}
                >
                  {item.text}
                </button>
              </Rail>
            ) : (
              <Rail key={item.key} last={last} icon={<IconBox kind="agent" filled />}>
                <button
                  type="button"
                  id={item.key}
                  onClick={() => onSelect(item.key)}
                  className={cn(
                    'hover:bg-canvasSubtle -mx-2 block w-[calc(100%+1rem)] rounded px-2 text-left',
                    selected === item.key && 'bg-canvasSubtle'
                  )}
                >
                  <span className="flex h-6 items-center gap-2">
                    <span className="text-basis font-mono text-sm">{run.agent}</span>
                    <span className="text-muted text-xs">Turn {item.n}</span>
                    {item.status === 'RUNNING' && <StatusLabel status={item.status} />}
                  </span>
                  {item.text && (
                    <span className="text-basis block whitespace-pre-wrap pb-1 pt-0.5 text-sm">
                      {item.text}
                    </span>
                  )}
                  {item.error && <ErrorText error={item.error} className="pb-1 pt-0.5" />}
                </button>
                {item.toolCalls.length > 0 && (
                  <div className="-mx-2 mt-1">
                    {item.toolCalls.map((call) => (
                      <ToolRow
                        key={call.key}
                        call={call}
                        thread={thread}
                        filters={filters}
                        selected={selected}
                        onSelect={onSelect}
                      />
                    ))}
                  </div>
                )}
              </Rail>
            );
          })}
          {run.status === 'RUNNING' && (
            <div className="pb-4">
              <Working />
            </div>
          )}
          {run.error && !turnsOf(run).some((turn) => turn.error === run.error) && (
            <ErrorText error={run.error} className="pb-5" />
          )}
        </div>
      )}
    </PanelCard>
  );
}

/* Details */

function Code({ value, wrap }: { value: unknown; wrap: boolean }) {
  const json = typeof value !== 'string';
  const text = typeof value === 'string' ? value : JSON.stringify(value, null, 2) ?? '';
  const lines = text.split('\n');
  return (
    <div className="bg-codeEditor flex-1 overflow-auto py-3 font-mono text-xs leading-5">
      {lines.map((line, index) => (
        <div key={index} className="flex">
          <span className="text-disabled w-10 shrink-0 select-none pr-3 text-right">
            {index + 1}
          </span>
          <span
            className={cn(
              'text-basis pr-4',
              wrap ? 'whitespace-pre-wrap break-all' : 'whitespace-pre'
            )}
          >
            {json ? <JsonLine line={line} /> : line}
          </span>
        </div>
      ))}
    </div>
  );
}

const kindLabel = { run: 'Run', turn: 'Turn', tool: 'Tool', message: 'Message' };

function Details({
  item,
  thread,
  getRunHref,
}: {
  item: ThreadItem;
  thread: Thread;
  getRunHref: (runId: string) => string;
}) {
  const run = item.kind === 'run' ? item : thread.runs.find((r) => r.id === item.runId);
  const tabs: Array<{ id: string; value: unknown }> = [];
  if (item.kind === 'tool') {
    if (item.output !== undefined && item.output !== null)
      tabs.push({ id: 'Output', value: item.output });
    if (item.error) tabs.push({ id: 'Error', value: item.error });
    tabs.push({ id: 'Input', value: item.input });
  } else if (item.kind === 'turn') {
    if (item.error) {
      // The error's own JSON body, laid out; the stored record is under Raw.
      tabs.push({ id: 'Error', value: splitError(item.error).json ?? item.error });
      tabs.push({ id: 'Raw', value: item.raw });
    } else {
      tabs.push({ id: 'Output', value: item.raw });
    }
  } else if (item.kind === 'message') {
    tabs.push({ id: 'Event', value: item.raw });
  } else if (item.error) {
    tabs.push({ id: 'Error', value: item.error });
  }
  const [tab, setTab] = useState(tabs[0]?.id);
  const [wrap, setWrap] = useState(true);
  useEffect(() => setTab(tabs[0]?.id), [item.key]);
  const current = tabs.find((t) => t.id === tab) ?? tabs[0];

  const title =
    item.kind === 'run'
      ? item.agent
      : item.kind === 'turn'
      ? `Turn ${item.n}`
      : item.kind === 'tool'
      ? item.agentAddress ?? item.name
      : item.from;

  return (
    <aside className="border-subtle flex w-[380px] shrink-0 flex-col border-l">
      <div className="flex flex-col gap-4 p-5">
        <h2 className="text-basis text-base">Details</h2>
        <Field label={item.kind === 'tool' && item.agentAddress ? 'Agent' : kindLabel[item.kind]}>
          <span className="font-mono">{title}</span>
        </Field>
        <div className="grid grid-cols-2 gap-x-4 gap-y-4">
          {item.kind !== 'message' && (
            <>
              <Field label="Status">
                <StatusLabel status={item.status} />
              </Field>
              <Field label="Duration">
                <span className="font-mono">
                  {duration(item.kind === 'tool' ? item.workMs : item.endedAt - item.startedAt)}
                </span>
              </Field>
            </>
          )}
          {item.kind === 'tool' && (
            <>
              <Field label="Called by">
                <span className="font-mono">{run?.agent}</span>
              </Field>
              <Field label="Turn">{item.turn}</Field>
              <Field label="Attempts">{Math.max(item.attempts.length, 1)}</Field>
            </>
          )}
          {item.kind === 'turn' && (
            <>
              <Field label="Agent">
                <span className="font-mono">{run?.agent}</span>
              </Field>
              {item.model && <Field label="Model">{item.model}</Field>}
              {item.usage && (
                <Field label="Tokens">
                  {item.usage.input ?? 0} in · {item.usage.output ?? 0} out
                </Field>
              )}
            </>
          )}
          {item.kind === 'run' && <Field label="Turns">{turnsOf(item).length}</Field>}
          {item.kind === 'message' && (
            <Field label="Received">
              <Time value={new Date(item.at)} />
            </Field>
          )}
          {run && (
            <Field label="Run">
              <a
                href={getRunHref(run.id)}
                target="_blank"
                rel="noreferrer"
                className="text-link block truncate font-mono hover:underline"
              >
                {run.id}
              </a>
            </Field>
          )}
        </div>
      </div>
      {current && (
        <>
          <div className="border-subtle flex items-center gap-4 border-b px-5">
            {tabs.map((t) => (
              <button
                key={t.id}
                type="button"
                onClick={() => setTab(t.id)}
                className={cn(
                  '-mb-px border-b-2 py-2 text-sm',
                  t.id === current.id
                    ? 'border-contrast text-basis'
                    : 'text-muted hover:text-basis border-transparent'
                )}
              >
                {t.id}
              </button>
            ))}
            <button
              type="button"
              onClick={() =>
                navigator.clipboard.writeText(
                  typeof current.value === 'string'
                    ? current.value
                    : JSON.stringify(current.value, null, 2)
                )
              }
              className="border-muted text-basis hover:bg-canvasSubtle ml-auto rounded border px-2.5 py-1 text-xs"
            >
              Copy
            </button>
            <button
              type="button"
              aria-pressed={wrap}
              onClick={() => setWrap(!wrap)}
              className={cn(
                'border-muted hover:bg-canvasSubtle rounded border px-2.5 py-1 text-xs',
                wrap ? 'text-basis bg-canvasSubtle' : 'text-muted'
              )}
            >
              Wrap
            </button>
          </div>
          <Code value={current.value} wrap={wrap} />
        </>
      )}
    </aside>
  );
}

function findItem(thread: Thread, key: string | undefined): ThreadItem | undefined {
  if (!key) return undefined;
  for (const run of thread.runs) {
    if (run.key === key) return run;
    for (const item of run.items) {
      if (item.key === key) return item;
      if (item.kind === 'turn') {
        const call = item.toolCalls.find((c) => c.key === key);
        if (call) return call;
      }
    }
  }
  return undefined;
}

function options(label: string, values: string[]) {
  return [{ value: '', label }, ...[...new Set(values)].map((value) => ({ value, label: value }))];
}

type Props = {
  thread: Thread;
  getRunHref: (runId: string) => string;
  // Thread key of the agent thread the page is narrowed to, when it is.
  scope?: string;
  onScopeChange?: (scope: string | undefined) => void;
};

export type ScopeStep = { scope: string | undefined; label: string };

// The way in to a scope, outermost first: the thread itself, then each agent
// thread opened on the way down.
export function scopePath(thread: Thread, scope: string | undefined): ScopeStep[] {
  const steps: ScopeStep[] = [];
  let run = scope ? thread.runs.find((r) => r.nested && r.threadKey === scope) : undefined;
  while (run) {
    steps.unshift({ scope: run.threadKey, label: run.agent });
    const parent = thread.runs.find((r) => r.id === run?.parentRunId);
    run = parent?.nested ? parent : undefined;
  }
  return [{ scope: undefined, label: thread.key }, ...steps];
}

type View = 'chat' | 'steps';
const viewKey = 'inngest.agents.threadView';
const readView = (): View =>
  typeof window !== 'undefined' && window.localStorage.getItem(viewKey) === 'steps'
    ? 'steps'
    : 'chat';

export function ThreadView({ thread: whole, getRunHref, scope, onScopeChange }: Props) {
  const [view, setView] = useState<View>(readView);
  const pickView = (next: View) => {
    window.localStorage.setItem(viewKey, next);
    setView(next);
  };

  // Narrowed to an agent thread, the page is that thread's runs and whatever
  // they started. The counts in the header stay the whole thread's.
  const scopeRuns = scope ? whole.runs.filter((r) => r.nested && r.threadKey === scope) : [];
  const scoped = scopeRuns.length > 0;
  const thread = useMemo(() => {
    if (!scoped) return whole;
    const ids = new Set(
      whole.runs.filter((r) => r.nested && r.threadKey === scope).map((r) => r.id)
    );
    for (let grew = true; grew; ) {
      grew = false;
      for (const run of whole.runs) {
        if (run.parentRunId && ids.has(run.parentRunId) && !ids.has(run.id)) {
          ids.add(run.id);
          grew = true;
        }
      }
    }
    return { ...whole, runs: whole.runs.filter((r) => ids.has(r.id)) };
  }, [whole, scope, scoped]);
  const roots = scoped ? scopeRuns : whole.runs.filter((r) => !r.parentRunId);
  const isRoot = (run: ThreadRun) => roots.some((r) => r.id === run.id);

  const [selected, setSelected] = useState<string>();
  const [filters, setFilters] = useState<Filters>(noFilters);
  const [collapsed, setCollapsed] = useState<string[]>([]);
  const item = findItem(thread, selected);
  const set = (patch: Partial<Filters>) => setFilters((current) => ({ ...current, ...patch }));

  const onSelect = (key: string) => setSelected((current) => (current === key ? undefined : key));
  const onSelectFromTimeline = (key: string) => {
    setSelected(key);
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

  // An agent's block opens its thread; any other block shows where it is.
  const onBlock = (block: TimelineBlock) => {
    const run = block.kind === 'agent' ? thread.runs.find((r) => r.key === block.key) : undefined;
    if (run?.nested && !isRoot(run) && onScopeChange) onScopeChange(run.threadKey);
    else onSelectFromTimeline(block.key);
  };

  const topRuns = thread.runs.filter(
    (run) =>
      isRoot(run) &&
      (!filters.run || run.id === filters.run) &&
      (!filters.agent || run.agent === filters.agent) &&
      (!(filters.tool || filters.status || filters.search) || visibleItems(run, filters).length > 0)
  );
  const calls = thread.runs.flatMap((run) => turnsOf(run).flatMap((turn) => turn.toolCalls));
  const filtered = Object.values(filters).some(Boolean);
  const allCollapsed = topRuns.length > 0 && topRuns.every((run) => collapsed.includes(run.id));

  return (
    <div className="flex h-full min-h-0">
      <div className="flex min-w-0 flex-1 flex-col gap-5 overflow-y-auto px-8 py-6">
        <div className="flex flex-wrap items-end justify-between gap-x-10 gap-y-4">
          <div className="flex flex-col gap-1.5">
            <StatusLabel status={whole.status} />
            <h1 className="text-basis font-mono text-lg">{whole.key}</h1>
          </div>
          <div className="flex items-start gap-8">
            <Field label="Runs">{whole.runs.length}</Field>
            <Field label="Turns">{whole.turns}</Field>
            <Field label="Tool calls">{whole.toolCalls}</Field>
            <Field label="Run time">
              <span className="font-mono">{duration(whole.runMs)}</span>
            </Field>
            <Field label="Working time">
              <span className="font-mono">
                {duration(
                  whole.runs
                    .filter((run) => !run.parentRunId)
                    .reduce((total, run) => total + runWorkMs(run), 0)
                )}
              </span>
            </Field>
            <Field label="Started">
              <Time value={new Date(whole.startedAt)} format="relative" />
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
        {scoped && onScopeChange && (
          <nav
            aria-label="Thread scope"
            className="border-subtle bg-canvasSubtle flex items-center gap-1 rounded-md border px-3 py-2 text-sm"
          >
            <span className="text-muted mr-2 text-xs">Viewing</span>
            {scopePath(whole, scope).map((step, index, steps) => {
              const last = index === steps.length - 1;
              return (
                <span key={step.scope ?? ''} className="flex min-w-0 items-center gap-1">
                  {index > 0 && <RiArrowRightSLine className="text-muted h-4 w-4 shrink-0" />}
                  {last ? (
                    <span className="text-basis truncate font-mono">{step.label}</span>
                  ) : (
                    <button
                      type="button"
                      onClick={() => onScopeChange(step.scope)}
                      className="text-link truncate font-mono hover:underline"
                    >
                      {step.label}
                    </button>
                  )}
                </span>
              );
            })}
            <button
              type="button"
              onClick={() => onScopeChange(undefined)}
              className="border-muted bg-canvasBase text-basis hover:bg-canvasMuted ml-auto shrink-0 rounded border px-2.5 py-0.5 text-xs"
            >
              Back to whole thread
            </button>
          </nav>
        )}
        {thread.truncated && (
          <p className="border-subtle text-muted rounded-md border px-4 py-2.5 text-sm">
            This thread is too long to load in full, so only its earliest runs and steps are shown.
            The counts above and the filters below cover what is shown.
          </p>
        )}
        {view === 'steps' && (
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
                ...(['COMPLETED', 'FAILED', 'RUNNING'] as const).map((value) => ({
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
        )}
        <Timeline
          thread={thread}
          selected={selected}
          onSelect={onSelectFromTimeline}
          onBlock={onBlock}
        />
        <Panel
          title="Conversation"
          flush
          action={
            <span className="flex items-center gap-4">
              {view === 'steps' && (
                <button
                  type="button"
                  className="text-basis hover:underline"
                  onClick={() => setCollapsed(allCollapsed ? [] : topRuns.map((run) => run.id))}
                >
                  {allCollapsed ? 'Expand all runs' : 'Collapse all runs'}
                </button>
              )}
              <span className="border-muted flex overflow-hidden rounded border">
                {(['chat', 'steps'] as const).map((option) => (
                  <button
                    key={option}
                    type="button"
                    aria-pressed={view === option}
                    onClick={() => pickView(option)}
                    className={cn(
                      'px-2.5 py-0.5 text-xs capitalize',
                      view === option ? 'bg-canvasMuted text-basis' : 'text-muted hover:text-basis'
                    )}
                  >
                    {option}
                  </button>
                ))}
              </span>
            </span>
          }
        >
          {view === 'chat' && (
            <div className="bg-canvasBase rounded-md">
              <ThreadChat
                key={scope ?? ''}
                thread={thread}
                runs={roots}
                selected={selected}
                onSelect={onSelect}
                onOpenThread={onScopeChange}
              />
            </div>
          )}
          {view === 'steps' && topRuns.length === 0 && (
            <EmptyMatches onClear={() => setFilters(noFilters)} />
          )}
          {view === 'steps' &&
            topRuns.map((run) => (
              <RunCard
                key={run.key}
                run={run}
                thread={thread}
                filters={filters}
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
      {item && <Details item={item} thread={thread} getRunHref={getRunHref} />}
    </div>
  );
}
