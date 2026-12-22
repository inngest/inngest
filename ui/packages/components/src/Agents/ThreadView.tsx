import { memo, useEffect, useMemo, useState } from 'react';
import { StatusDot } from '@inngest/components/Status/StatusDot';
import { getStatusTextClass } from '@inngest/components/Status/statusClasses';
import { Time } from '@inngest/components/Time';
import { Tooltip, TooltipContent, TooltipTrigger } from '@inngest/components/Tooltip';
import { cn } from '@inngest/components/utils/classNames';
import { RiArrowDownSLine, RiArrowRightSLine, RiCloseLine, RiTeamLine } from '@remixicon/react';

import { messageText, type PlannedBlock } from './buildThread';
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

const statusLabel: Record<ItemStatus, string> = {
  COMPLETED: 'Completed',
  FAILED: 'Failed',
  CANCELLED: 'Cancelled',
  RUNNING: 'Running',
};

function StatusLabel({ status }: { status: ItemStatus }) {
  return (
    <span className="flex items-center gap-1.5">
      <StatusDot status={status} size="small" />
      <span className={cn('text-sm', getStatusTextClass(status))}>{statusLabel[status]}</span>
    </span>
  );
}

type Selection = { selected: string | undefined; onSelect: (key: string) => void };

type Filters = { run: string; status: string; agent: string; tool: string; search: string };
const noFilters: Filters = { run: '', status: '', agent: '', tool: '', search: '' };

function turnsOf(run: ThreadRun): ThreadTurn[] {
  return run.items.filter((item): item is ThreadTurn => item.kind === 'turn');
}

// One line saying what a tool call did, from its real input and output.
function summary(call: ThreadToolCall): string {
  if (call.error) return call.error;
  if (call.agentAddress) {
    const input = call.input as { input?: unknown } | undefined;
    return messageText(input?.input ?? call.input);
  }
  if (call.output === undefined || call.output === null) return '';
  return compact(call.output);
}

// `existing: 12, query: "bakery"` from the real output; nothing is added.
function compact(value: unknown, depth = 0): string {
  if (typeof value === 'string') return depth === 0 ? value : JSON.stringify(value);
  if (value === null || typeof value !== 'object') return String(value);
  if (Array.isArray(value)) {
    if (depth > 0) return `${value.length} items`;
    return value.length <= 3 && value.every((v) => typeof v !== 'object')
      ? value.map((v) => compact(v, 1)).join(', ')
      : `${value.length} items`;
  }
  if (depth > 0) return '{...}';
  return Object.entries(value)
    .map(([key, v]) => `${key}: ${compact(v, 1)}`)
    .join(', ');
}

/* Timeline */

const ROW = 24;

function blockClass(block: PlannedBlock): string {
  if (block.tone === 'failed') {
    return block.kind === 'agent'
      ? 'border-error text-error bg-canvasBase border'
      : 'bg-status-failed text-onContrast';
  }
  if (block.tone === 'cancelled') return 'border-status-cancelled text-muted bg-canvasBase border';
  if (block.tone === 'retried') return 'bg-accent-xSubtle border-warning text-warning border';
  if (block.tone === 'running') {
    return block.kind === 'agent'
      ? 'border-status-running text-status-running bg-canvasBase border'
      : 'bg-status-running text-onContrast animate-pulse';
  }
  if (block.kind === 'agent') return 'border-muted text-basis bg-canvasBase border';
  if (block.kind === 'model') return 'border-subtle bg-canvasSubtle text-muted border';
  return 'bg-canvasMuted text-basis border border-subtle';
}

const ticks = [0, 0.25, 0.5, 0.75, 1];

// Blocks grow in a row at a time when the timeline first draws. Where they
// sit after that is eased frame by frame in useLiveTimeline; only the move
// between rows is left to CSS.
const timelineMotion = `
.agents-block[data-fit="0"] > *, .agents-block[data-fit="1"] > [data-duration] { display: none; }
@keyframes agents-block-in { from { opacity: 0; transform: scaleX(0.5); } }
.agents-block { transform-origin: left center; transition: top 320ms cubic-bezier(0.2, 0.8, 0.2, 1); }
.agents-block-in { animation: agents-block-in 420ms cubic-bezier(0.2, 0.8, 0.2, 1) both; }
.agents-rows { transition: height 320ms cubic-bezier(0.2, 0.8, 0.2, 1); }
@media (prefers-reduced-motion: reduce) { .agents-block, .agents-block-in, .agents-rows { transition: none; animation: none; } }
`;

type BlockProps = { block: PlannedBlock; selected: boolean; entering: boolean };

// Drawn once and then left alone: useLiveTimeline moves the element itself, so
// a thread that is still going does not render every block on every frame.
const Block = memo(
  function Block({ block, selected, entering }: BlockProps) {
    return (
      <button
        type="button"
        aria-label={block.label}
        data-block={block.id}
        style={{
          animationDelay: entering ? `${80 + block.depth * 110}ms` : undefined,
          top: block.depth * ROW,
          height: ROW - 3,
        }}
        className={cn(
          entering && 'agents-block-in',
          'agents-block absolute flex min-w-[3px] items-center justify-between gap-2 overflow-hidden rounded-sm font-mono text-[11px]',
          blockClass(block),
          selected && 'ring-contrast ring-1'
        )}
      >
        <span className="flex min-w-0 items-center gap-1 pl-1.5">
          {block.kind === 'agent' && <RiTeamLine className="h-3 w-3 shrink-0" />}
          <span className="truncate">{block.label}</span>
        </span>
        {!block.starting && (
          <span data-duration className="shrink-0 pr-1.5 opacity-80">
            {duration(block.durationMs)}
          </span>
        )}
      </button>
    );
  },
  (a, b) =>
    a.selected === b.selected &&
    a.entering === b.entering &&
    a.block.id === b.block.id &&
    a.block.label === b.block.label &&
    a.block.tone === b.block.tone &&
    a.block.depth === b.block.depth &&
    a.block.starting === b.block.starting &&
    // The duration of live work is written straight to the element.
    a.block.live === b.block.live &&
    (a.block.live !== undefined || a.block.durationMs === b.block.durationMs)
);

function Timeline({ thread, selected, onSelect }: { thread: Thread } & Selection) {
  const { plan, ref } = useLiveTimeline(thread, duration);
  const [entering, setEntering] = useState(true);
  const [hovered, setHovered] = useState<{ id: string; style: React.CSSProperties }>();
  useEffect(() => {
    const timer = setTimeout(() => setEntering(false), 1400);
    return () => clearTimeout(timer);
  }, []);

  const blockAt = (target: EventTarget): HTMLElement | null =>
    target instanceof Element ? target.closest<HTMLElement>('[data-block]') : null;
  const hover = (target: EventTarget) => {
    const el = blockAt(target);
    const id = el?.dataset.block;
    if (!el || !id) return setHovered(undefined);
    const { left, width, top, height } = el.style;
    setHovered((current) =>
      current?.id === id ? current : { id, style: { left, width, top, height } }
    );
  };
  const tip = hovered && plan.blocks.find((block) => block.id === hovered.id);

  return (
    <Panel title="Timeline" action="Working time only - waits between steps are not drawn">
      <div className="px-4 pb-4 pt-3" ref={ref}>
        <style>{timelineMotion}</style>
        <div className="text-muted relative mb-1 h-4 font-mono text-[11px]">
          {ticks.map((tick) => (
            <span
              key={tick}
              data-tick={tick}
              className={cn(
                'absolute',
                tick === 1 ? '-translate-x-full' : tick > 0 && '-translate-x-1/2'
              )}
              style={{ left: `${tick * 100}%` }}
            />
          ))}
        </div>
        <div
          data-rows
          className="agents-rows relative"
          style={{ height: Math.max(plan.rows, 2) * ROW }}
          onClick={(event) => {
            const id = blockAt(event.target)?.dataset.block;
            const block = plan.blocks.find((b) => b.id === id);
            if (block) onSelect(block.key);
          }}
          onMouseOver={(event) => hover(event.target)}
          onMouseLeave={() => setHovered(undefined)}
          onFocus={(event) => hover(event.target)}
          onBlur={() => setHovered(undefined)}
        >
          {ticks.map((tick) => (
            <span
              key={tick}
              className="border-subtle absolute bottom-0 top-0 border-l"
              style={{ left: `${tick * 100}%` }}
            />
          ))}
          {plan.blocks.map((block) => (
            <Block
              key={block.id}
              block={block}
              selected={selected === block.key}
              entering={entering}
            />
          ))}
          {hovered && tip && (
            <Tooltip open key={tip.id}>
              <TooltipTrigger asChild>
                <span className="pointer-events-none absolute" style={hovered.style} />
              </TooltipTrigger>
              <TooltipContent className="text-xs">
                <span className="font-mono">{tip.label}</span>
                {!tip.starting &&
                  ` · ${duration(
                    tip.durationMs + (tip.live === undefined ? 0 : Date.now() - tip.live)
                  )}`}
                {tip.live !== undefined && ' · in progress'}
                {tip.tone === 'retried' && ' · failed, retried'}
                {tip.tone === 'failed' && ' · failed'}
                {tip.tone === 'cancelled' && ' · cancelled'}
              </TooltipContent>
            </Tooltip>
          )}
        </div>
      </div>
    </Panel>
  );
}

/* Conversation */

function runWorkMs(run: ThreadRun): number {
  return run.items.reduce((total, item) => {
    if (item.kind !== 'turn') return total;
    const tools = item.toolCalls.reduce((sum, call) => sum + call.workMs, 0);
    return total + (item.endedAt - item.startedAt) + tools;
  }, 0);
}

function ToolRow({
  call,
  thread,
  matching,
  selected,
  onSelect,
}: { call: ThreadToolCall; thread: Thread; matching: Matching } & Selection) {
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
              {visibleTurns(run, matching).map((turn) => (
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
                      matching={matching}
                      selected={selected}
                      onSelect={onSelect}
                    />
                  ))}
                </div>
              ))}
              {run.status === 'RUNNING' && <Working starting={run.queued} />}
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

function Working({ starting }: { starting: boolean }) {
  return (
    <div className="flex items-center gap-3 px-2 py-1.5">
      <StatusDot status="RUNNING" size="small" />
      <span className={cn('text-sm', getStatusTextClass('RUNNING'))}>
        {starting ? 'Starting...' : 'Running'}
      </span>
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

function callMatches(call: ThreadToolCall, filters: Filters): boolean {
  if (filters.tool && call.name !== filters.tool) return false;
  if (filters.status && call.status !== filters.status) return false;
  if (
    filters.search &&
    !matches(`${call.name} ${summary(call)} ${JSON.stringify(call.input ?? '')}`, filters.search)
  )
    return false;
  return true;
}

// Keys of the messages, turns and tool calls the filters leave in, or nothing
// when no filter is set. A call that started another agent stays while
// anything in that agent's runs matches, however deep.
function matchingKeys(thread: Thread, filters: Filters): Set<string> | undefined {
  if (!filters.tool && !filters.status && !filters.search) return undefined;
  const keys = new Set<string>();
  const byId = new Map(thread.runs.map((run) => [run.id, run]));
  const done = new Map<string, boolean>();

  const visit = (run: ThreadRun): boolean => {
    const known = done.get(run.id);
    if (known !== undefined) return known;
    done.set(run.id, false);
    let any = false;
    for (const item of run.items) {
      if (item.kind === 'message') {
        if (!filters.tool && !filters.status && matches(item.text, filters.search)) {
          keys.add(item.key);
          any = true;
        }
        continue;
      }
      if (
        !filters.tool &&
        (!filters.status || item.status === filters.status) &&
        (!filters.search || matches(`${item.text} ${item.error ?? ''}`, filters.search))
      ) {
        keys.add(item.key);
        any = true;
      }
      for (const call of item.toolCalls) {
        const inside = call.childRunIds.map((id) => {
          const child = byId.get(id);
          return child ? visit(child) : false;
        });
        if (callMatches(call, filters) || inside.some(Boolean)) {
          keys.add(call.key);
          any = true;
        }
      }
    }
    done.set(run.id, any);
    return any;
  };
  thread.runs.forEach(visit);
  return keys;
}

type Matching = Set<string> | undefined;

// The turns of a run that pass the filters, each with only its matching calls.
function visibleTurns(run: ThreadRun, matching: Matching): ThreadTurn[] {
  if (!matching) return turnsOf(run);
  return turnsOf(run).flatMap((turn) => {
    const toolCalls = turn.toolCalls.filter((call) => matching.has(call.key));
    const self = matching.has(turn.key);
    if (!self && toolCalls.length === 0) return [];
    return [{ ...turn, text: self ? turn.text : '', toolCalls }];
  });
}

// The messages and turns of a run that the filters leave in, in order.
function visibleItems(run: ThreadRun, matching: Matching): Array<ThreadMessage | ThreadTurn> {
  const messages = run.items.filter(
    (item): item is ThreadMessage =>
      item.kind === 'message' && (!matching || matching.has(item.key))
  );
  return [...messages, ...visibleTurns(run, matching)].sort(
    (a, b) =>
      (a.kind === 'message' ? a.at : a.startedAt) - (b.kind === 'message' ? b.at : b.startedAt)
  );
}

function RunCard({
  run,
  thread,
  matching,
  collapsed,
  onToggle,
  selected,
  onSelect,
}: {
  run: ThreadRun;
  thread: Thread;
  matching: Matching;
  collapsed: boolean;
  onToggle: () => void;
} & Selection) {
  const items = visibleItems(run, matching);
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
                        matching={matching}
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
              <Working starting={run.queued} />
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

// One line of pretty-printed JSON, coloured with the editor theme's tokens.
const jsonToken =
  /("(?:[^"\\]|\\.)*")(\s*:)?|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)|(true|false|null)|([{}[\],])/g;

function JsonLine({ line }: { line: string }) {
  const parts: React.ReactNode[] = [];
  let at = 0;
  for (const match of line.matchAll(jsonToken)) {
    const start = match.index ?? 0;
    if (start > at) parts.push(line.slice(at, start));
    const [, text, colon, number, keyword, bracket] = match;
    if (text !== undefined) {
      parts.push(
        <span key={start} className={colon ? 'text-codeStringKeyJson' : 'text-codeStringValueJson'}>
          {text}
        </span>
      );
      if (colon) parts.push(colon);
    } else if (number !== undefined) {
      parts.push(
        <span key={start} className="text-codeNumberJson">
          {number}
        </span>
      );
    } else if (keyword !== undefined) {
      parts.push(
        <span key={start} className="text-codeKeywordJson">
          {keyword}
        </span>
      );
    } else {
      parts.push(
        <span key={start} className="text-codeDelimiterBracketJson">
          {bracket}
        </span>
      );
    }
    at = start + match[0].length;
  }
  if (at < line.length) parts.push(line.slice(at));
  return <>{parts}</>;
}

// Errors often arrive as text with a JSON body jammed on the end, e.g.
// `401 {"type":"error",...}`. Splits the two so the JSON can be laid out.
function splitError(error: string): { text: string; json?: unknown } {
  const start = error.search(/[{[]/);
  if (start === -1) return { text: error };
  const end = Math.max(error.lastIndexOf('}'), error.lastIndexOf(']'));
  if (end <= start) return { text: error };
  try {
    const json: unknown = JSON.parse(error.slice(start, end + 1));
    return { text: `${error.slice(0, start)}${error.slice(end + 1)}`.trim(), json };
  } catch {
    return { text: error };
  }
}

// One line for the failure banner: the text plus the JSON's own message.
function errorSummary(error: string): string {
  const { text, json } = splitError(error);
  if (json === undefined) return error;
  const find = (value: unknown): string | undefined => {
    if (!value || typeof value !== 'object') return undefined;
    const record = value as Record<string, unknown>;
    if (typeof record.message === 'string') return record.message;
    return find(record.error);
  };
  const message = find(json);
  return message ? [text, message].filter(Boolean).join(' ') : error;
}

function ErrorText({ error, className }: { error: string; className?: string }) {
  const { text, json } = splitError(error);
  return (
    <span className={cn('flex flex-col gap-1.5 text-left text-sm', className)}>
      {text && <span className="text-error whitespace-pre-wrap">{text}</span>}
      {json !== undefined && (
        <span className="bg-codeEditor border-subtle text-basis block overflow-x-auto rounded border px-3 py-2 font-mono text-xs leading-5">
          {JSON.stringify(json, null, 2)
            .split('\n')
            .map((line, index) => (
              <span key={index} className="block whitespace-pre">
                <JsonLine line={line} />
              </span>
            ))}
        </span>
      )}
    </span>
  );
}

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
  onClose,
}: {
  item: ThreadItem;
  thread: Thread;
  getRunHref: (runId: string) => string;
  onClose: () => void;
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
        <div className="flex items-center justify-between">
          <h2 className="text-basis text-base">Details</h2>
          <Tooltip>
            <TooltipTrigger asChild>
              <button
                type="button"
                aria-label="Close details"
                onClick={onClose}
                className="text-muted hover:text-basis hover:bg-canvasSubtle -mr-1.5 rounded p-1.5"
              >
                <RiCloseLine className="h-4 w-4" />
              </button>
            </TooltipTrigger>
            <TooltipContent className="text-xs">Close · Esc</TooltipContent>
          </Tooltip>
        </div>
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
};

export function ThreadView({ thread, getRunHref }: Props) {
  const [selected, setSelected] = useState<string>();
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
        <Details
          item={item}
          thread={thread}
          getRunHref={getRunHref}
          onClose={() => setSelected(undefined)}
        />
      )}
    </div>
  );
}
