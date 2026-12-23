import { useLayoutEffect, useMemo, useRef, useState } from 'react';
import { Link } from '@inngest/components/Link/Link';
import { cn } from '@inngest/components/utils/classNames';

import { AgentIcon } from './AgentIcon';
import {
  IconBox,
  PanelCard,
  StatusDot,
  duration,
  focusRing,
  hairline,
  linkClass,
} from './primitives';
import type { Scope } from './scope';
import {
  ErrorText,
  StatusLabel,
  ago,
  attemptKey,
  callName,
  groupKey,
  replyText,
  runWorkMs,
  sender,
  shortId,
  statusLabel,
  stepsOf,
  summary,
  turnsOf,
  visibleItems,
  visibleTurns,
  withGaps,
  worstStatus,
  type Gap,
  type Matching,
  type Selection,
} from './threadShared';
import type {
  ItemStatus,
  Thread,
  ThreadMessage,
  ThreadRun,
  ThreadToolCall,
  ThreadTurn,
} from './threadTypes';

export type Rows = Selection & {
  thread: Thread;
  matching: Matching;
  // What the timeline is zoomed to.
  scope?: Scope;
  // What the filters alone leave in, whatever the zoom.
  passing?: Matching;
  // A tool, status or search is picked, so rows open onto what matched.
  filtered?: boolean;
  // Widens the zoom to take in more of the thread.
  onReach?: (items: Reachable[]) => void;
  // Clears the filters and brings `item`, which they hid, into view.
  onClearFilters?: (item: Reachable) => void;
  // The width the names of the steps share; RunCard sets it.
  column?: number;
  // Rows the reader has opened or closed; the rest follow their default.
  openRows: Record<string, boolean>;
  setOpenRow: (key: string, open: boolean) => void;
  getEventHref?: (eventId: string) => string;
  getThreadHref?: (threadKey: string) => string;
};

export type Reachable = ThreadRun | ThreadTurn | ThreadToolCall | ThreadMessage;

// Says that something was left out here, and brings the nearest of it back.
export function GapRow<T extends Reachable>({
  gap: { where, hidden },
  unit,
  rows: { passing, onReach, onClearFilters },
  together,
  className,
}: {
  gap: Gap<T>;
  unit: string;
  rows: Pick<Rows, 'passing' | 'onReach' | 'onClearFilters'>;
  // They ran side by side, so neither earlier nor later.
  together?: boolean;
  className?: string;
}) {
  // What the filters would hide anyway cannot be reached by zooming out.
  const reachable = hidden.filter((item) => !passing || passing.has(item.key));
  const zoomed = reachable.length > 0;
  const counted = zoomed ? reachable : hidden;
  // Messages sit among a run's turns, and must not be counted as turns.
  const turns = counted.filter((item) => item.kind !== 'message');
  const count = turns.length || counted.length;
  const noun = turns.length ? unit : 'message';
  const things = `${noun}${count === 1 ? '' : 's'}`;
  const nearest = where === 'after' ? reachable[0] : reachable[reachable.length - 1];
  const label = !zoomed
    ? `${count} ${things} hidden by filters`
    : together
    ? `${count} more in this turn`
    : where === 'between'
    ? `${count} ${things} in between`
    : `${count} ${where === 'before' ? 'earlier' : 'later'} ${things}`;
  return (
    <button
      type="button"
      title={zoomed ? 'Zoom out to show the next one' : 'Clear filters'}
      onClick={(event) => {
        event.stopPropagation();
        const hiddenOne = where === 'after' ? hidden[0] : hidden[hidden.length - 1];
        if (!zoomed) hiddenOne && onClearFilters?.(hiddenOne);
        else onReach?.(together || !nearest ? reachable : [nearest]);
      }}
      className={cn(
        'text-muted hover:text-basis flex min-h-[32px] items-center gap-1.5 self-start rounded text-left text-xs',
        focusRing,
        className
      )}
    >
      {label}
      <AgentIcon
        name="down"
        className={cn('h-3 w-3', where === 'before' && zoomed && !together && 'rotate-180')}
      />
    </button>
  );
}

// The grey fill that bleeds 8px past a row, behind what it holds.
const bleed =
  "relative isolate before:absolute before:-inset-x-2 before:inset-y-0 before:-z-10 before:rounded-md before:content-['']";

const rowClass = (selected: boolean) =>
  cn(
    bleed,
    'flex min-h-[36px] cursor-pointer items-center gap-2.5 py-1.5 text-sm',
    selected ? 'before:bg-canvasSubtle' : 'hover:before:bg-canvasSubtle/60'
  );

const divider = cn('border-t', hairline);

function Chevron({ open, label, onClick }: { open: boolean; label: string; onClick: () => void }) {
  return (
    <button
      type="button"
      aria-label={label}
      aria-expanded={open}
      onClick={(event) => {
        event.stopPropagation();
        onClick();
      }}
      className={cn(
        'text-subtle grid h-4 w-4 shrink-0 place-items-center rounded hover:bg-[rgb(var(--color-border-subtle))]',
        focusRing
      )}
    >
      <AgentIcon
        name="right"
        className={cn(
          'h-3 w-3 transition-transform duration-150 ease-[ease] motion-reduce:transition-none',
          open && 'rotate-90'
        )}
      />
    </button>
  );
}

// A row is open when something in it failed or is still going. It stays open
// when what was going finishes, so nothing closes under the reader.
function useOpen(rows: Rows, key: string, status: ItemStatus, byDefault = false) {
  const [wasRunning, setWasRunning] = useState(status === 'RUNNING');
  if (status === 'RUNNING' && !wasRunning) setWasRunning(true);
  const open =
    rows.openRows[key] ??
    (byDefault ||
      wasRunning ||
      status === 'FAILED' ||
      rows.scope?.open.has(key) ||
      // Filters and ranges say nothing of where the matches are, so show them all.
      rows.filtered ||
      (rows.matching !== undefined && !rows.scope?.focus));
  return { open, toggle: () => rows.setOpenRow(key, !open) };
}

// Beside the panel on a small window a row has only room to say what it was.
const unlessTiny = '[@container(max-width:240px)]:hidden';

// How far each level of nesting moves a row in.
const indent = 27;

// Wide enough for most names at any depth, so that a live thread's summaries
// do not shift over when its first nested call arrives.
const leastColumn = 175;

const nameWidth = (column = leastColumn, depth: number) => Math.max(column - depth * indent, 69);

// Where every summary starts: past the longest name there is, at whatever depth,
// so none is cut off to keep the column.
function nameColumn(thread: Thread): number {
  let column = leastColumn;
  const visit = (run: ThreadRun, depth: number) => {
    for (const turn of turnsOf(run)) {
      for (const step of stepsOf(turn.toolCalls)) {
        const calls = step.kind === 'call' ? [step.call] : step.calls;
        const at = step.kind === 'call' ? depth : depth + 1;
        for (const call of calls) {
          // A character of the mono face is 8.4px.
          column = Math.max(column, at * indent + Math.ceil(callName(call).length * 8.5));
          for (const child of childRuns(thread, call)) visit(child, at + 1);
        }
      }
    }
  };
  for (const run of thread.runs) if (run.threadKey === thread.key) visit(run, 0);
  return Math.min(column, 300);
}

function Row({
  id,
  rows,
  status,
  icon,
  name,
  nameDepth,
  column,
  text,
  ms,
  open,
  onToggle,
  onClick,
  link,
  first,
}: {
  id: string;
  rows: Rows;
  status: ItemStatus;
  icon: 'agent' | 'tool';
  name: string;
  // Unset for a group, whose name takes what it needs.
  nameDepth?: number;
  column?: number;
  text: string;
  ms: number;
  open?: boolean;
  onToggle?: () => void;
  onClick: () => void;
  link?: React.ReactNode;
  first: boolean;
}) {
  const failed = status === 'FAILED';
  return (
    <div
      id={id}
      onClick={onClick}
      className={cn(
        rowClass(rows.selected === id),
        '[container-type:inline-size]',
        !first && divider
      )}
    >
      <button
        type="button"
        aria-pressed={rows.selected === id}
        className={cn('flex min-w-0 flex-1 items-center gap-2.5 rounded text-left', focusRing)}
      >
        <StatusDot status={status} />
        <IconBox kind={icon} failed={failed} className={unlessTiny} />
        <span
          title={name}
          style={nameDepth === undefined ? undefined : { width: nameWidth(column, nameDepth) }}
          className={cn(
            'min-w-0 truncate',
            nameDepth !== undefined && 'font-mono',
            failed ? 'text-error' : 'text-basis'
          )}
        >
          {name}
        </span>
        <span className={cn('text-subtle min-w-0 flex-1 truncate', unlessTiny)}>{text}</span>
      </button>
      {link}
      <span
        className={cn(
          'text-muted ml-auto w-14 shrink-0 text-right font-mono text-xs leading-5',
          unlessTiny
        )}
      >
        {duration(ms)}
      </span>
      <span className="w-4 shrink-0">
        {onToggle && (
          <Chevron open={!!open} label={open ? 'Collapse' : 'Expand'} onClick={onToggle} />
        )}
      </span>
    </div>
  );
}

function Nest({ failed, children }: { failed: boolean; children: React.ReactNode }) {
  return (
    <div
      className={cn(
        'mb-1.5 ml-[11px] border-l-[1.5px] border-t pl-4',
        hairline,
        failed && 'border-l-[#e5574d] dark:border-l-[#cb2a1d]'
      )}
    >
      {children}
    </div>
  );
}

function Attempts({ call, depth, rows }: { call: ThreadToolCall; depth: number; rows: Rows }) {
  return (
    <div data-attempts>
      {call.attempts.map((attempt, index) => {
        const key = attemptKey(call, index);
        return (
          <div
            key={key}
            id={key}
            onClick={() => rows.onSelect(key)}
            className={cn(rowClass(rows.selected === key), '!min-h-[32px] !py-1')}
          >
            <button
              type="button"
              aria-pressed={rows.selected === key}
              className={cn(
                'flex min-w-0 flex-1 items-center gap-2.5 rounded text-left',
                focusRing
              )}
            >
              <span className="w-2.5 shrink-0" />
              <StatusDot status={attempt.status} className="mr-3.5" />
              <span
                className="text-basis min-w-0 truncate"
                style={{ width: nameWidth(rows.column, depth) }}
              >
                Attempt {attempt.attempt + 1}
              </span>
              <span className="text-subtle min-w-0 flex-1 truncate">
                {attempt.error ?? statusLabel[attempt.status]}
              </span>
            </button>
            <span className="text-muted w-14 shrink-0 text-right font-mono text-xs leading-5">
              {duration(attempt.endedAt - attempt.startedAt)}
            </span>
            <span className="w-4 shrink-0" />
          </div>
        );
      })}
    </div>
  );
}

// Whether how the run itself is going belongs to what is shown.
const inScope = ({ scope }: Rows, run: ThreadRun) => !scope || scope.keys.has(run.key);

const isRunning = (call: ThreadToolCall) => call.status === 'RUNNING';

const childRuns = (thread: Thread, call: ThreadToolCall) =>
  thread.runs.filter((run) => call.childRunIds.includes(run.id));

// For a started agent, the time its runs spent working, as the timeline shows.
function callMs(thread: Thread, call: ThreadToolCall): number {
  const children = childRuns(thread, call);
  return children.length > 0
    ? children.reduce((total, run) => total + runWorkMs(run), 0)
    : call.workMs;
}

function ToolRow({
  call,
  depth,
  first,
  rows,
}: {
  call: ThreadToolCall;
  depth: number;
  first: boolean;
  rows: Rows;
}) {
  const children = childRuns(rows.thread, call);
  const retried = call.attempts.length > 1;
  // A row whose agent's steps are all filtered out has nothing to open.
  const shown = children.filter(
    ({ key, status, items }) =>
      !rows.matching ||
      (rows.matching.has(key) &&
        (status === 'RUNNING' ||
          items.some(
            (item) =>
              item.kind === 'turn' &&
              (rows.matching!.has(item.key) ||
                item.toolCalls.some((c) => rows.matching!.has(c.key)))
          )))
  );
  const expandable = shown.length > 0 || retried;
  const status = call.status;
  const { open, toggle } = useOpen(rows, call.key, status);
  // The thread the started agent works in, which has a page of its own.
  const nested = children.find((run) => run.threadKey !== rows.thread.key);
  return (
    <>
      <Row
        id={call.key}
        rows={rows}
        status={status}
        icon={call.agentAddress ? 'agent' : 'tool'}
        name={callName(call)}
        nameDepth={depth}
        column={rows.column}
        text={summary(call)}
        ms={callMs(rows.thread, call)}
        open={open}
        onToggle={expandable ? toggle : undefined}
        onClick={() => rows.onSelect(call.key)}
        first={first}
        link={
          open &&
          nested &&
          rows.getThreadHref && (
            <Link
              to={rows.getThreadHref(nested.threadKey) as never}
              onClick={(event: React.MouseEvent) => event.stopPropagation()}
              // A narrow row has no room for it; the details panel links there too.
              className={cn(
                'shrink-0 whitespace-nowrap no-underline [@container(max-width:560px)]:hidden',
                linkClass
              )}
            >
              Open nested thread
            </Link>
          )
        }
      />
      {open && shown.length > 0 && (
        <Nest failed={status === 'FAILED'}>
          {shown.map((run) => (
            <ChildRun key={run.key} run={run} depth={depth + 1} rows={rows} />
          ))}
        </Nest>
      )}
      {expandable && open && retried && <Attempts call={call} depth={depth} rows={rows} />}
    </>
  );
}

// An agent this one started: its steps, and what it said only when it took none.
function ChildRun({ run, depth, rows }: { run: ThreadRun; depth: number; rows: Rows }) {
  const turns = visibleTurns(run, rows.matching);
  const calls = turns.flatMap((turn) => turn.toolCalls);
  return (
    <div id={run.key} className={cn('[&+&]:border-t', hairline)}>
      <Steps
        turnKey={run.key}
        calls={calls}
        all={turnsOf(run).flatMap((turn) => turn.toolCalls)}
        depth={depth}
        rows={rows}
      />
      {turns.map((turn) =>
        turn.error || (calls.length === 0 && turn.text) ? (
          <div key={turn.key} id={turn.key} className="py-1.5 text-sm">
            {turn.error ? (
              <ErrorText error={turn.error} />
            ) : (
              <p className="text-basis whitespace-pre-wrap">{turn.text}</p>
            )}
          </div>
        ) : null
      )}
      <Closing
        show={run.status === 'RUNNING' && inScope(rows, run) && !calls.some(isRunning)}
        ease={run.status !== 'RUNNING'}
      >
        <Working starting={run.queued} />
      </Closing>
    </div>
  );
}

function GroupRow({
  id,
  calls,
  depth,
  first,
  rows,
}: {
  id: string;
  calls: ThreadToolCall[];
  depth: number;
  first: boolean;
  rows: Rows;
}) {
  const status = worstStatus(calls.map((call) => call.status));
  const { open, toggle } = useOpen(rows, id, status, true);
  return (
    <>
      <Row
        id={id}
        rows={rows}
        status={status}
        icon="agent"
        name={`Asked ${calls.length} agents`}
        text=""
        // They run side by side, so the longest is how long the turn waited.
        ms={Math.max(...calls.map((call) => callMs(rows.thread, call)))}
        open={open}
        onToggle={toggle}
        onClick={() => rows.onSelect(id)}
        first={first}
      />
      {open && (
        <Nest failed={status === 'FAILED'}>
          {calls.map((call, index) => (
            <ToolRow key={call.key} call={call} depth={depth + 1} first={!index} rows={rows} />
          ))}
        </Nest>
      )}
    </>
  );
}

function Steps({
  turnKey,
  calls,
  all,
  together,
  depth,
  rows,
}: {
  turnKey: string;
  calls: ThreadToolCall[];
  // The calls there are, for saying which are not shown.
  all: ThreadToolCall[];
  // All from one turn, which asks for its calls at once.
  together?: boolean;
  depth: number;
  rows: Rows;
}) {
  if (calls.length === 0) return null;
  const steps = stepsOf(calls);
  const shown = new Set(calls.map((call) => call.key));
  const gaps = withGaps(all, (call) => shown.has(call.key)).flatMap((entry) =>
    'hidden' in entry ? [entry] : []
  );
  const gap = (where: Gap<ThreadToolCall>['where']) => {
    const hidden = together
      ? where === 'after'
        ? gaps.flatMap((g) => g.hidden)
        : []
      : gaps.filter((g) => g.where === where).flatMap((g) => g.hidden);
    return (
      hidden.length > 0 && (
        <GapRow
          gap={{ where, hidden }}
          unit="step"
          rows={rows}
          together={together}
          // In line with the names of the steps.
          className="ml-[54px]"
        />
      )
    );
  };
  return (
    // No rule above a row that follows a list of attempts, as designed.
    <div className="flex flex-col [&>[data-attempts]+*]:border-t-0">
      {gap('before')}
      {gap('between')}
      {steps.map((step, index) =>
        step.kind === 'call' ? (
          <ToolRow key={step.call.key} call={step.call} depth={depth} first={!index} rows={rows} />
        ) : (
          <GroupRow
            key={groupKey(turnKey)}
            id={groupKey(turnKey)}
            calls={step.calls}
            depth={depth}
            first={!index}
            rows={rows}
          />
        )
      )}
      {gap('after')}
    </div>
  );
}

// `onZoomOut` is set when what matches is outside the part being looked at.
export function EmptyMatches({
  onClear,
  onZoomOut,
}: {
  onClear: () => void;
  onZoomOut?: () => void;
}) {
  return (
    <PanelCard className="text-muted flex flex-col items-center gap-2 py-10 text-sm">
      {onZoomOut ? 'Nothing matches in this part of the thread.' : 'Nothing matches these filters.'}
      <button type="button" onClick={onZoomOut ?? onClear} className={linkClass}>
        {onZoomOut ? 'Show matches in the full thread' : 'Clear filters'}
      </button>
    </PanelCard>
  );
}

function Working({ starting }: { starting: boolean }) {
  return (
    <div className="text-link flex min-h-[36px] items-center gap-2.5 py-1.5 text-sm">
      <StatusDot status="RUNNING" />
      {starting ? 'Starting...' : 'Running'}
    </div>
  );
}

// Keeps what is no longer wanted while it closes, so that the page does not
// jump. Something taking its place does so at once, without `ease`.
function Closing({
  show,
  ease,
  children,
}: {
  show: boolean;
  ease: boolean;
  children: React.ReactNode;
}) {
  const box = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(show);
  if (show && !open) setOpen(true);

  useLayoutEffect(() => {
    const element = box.current;
    if (show || !element) return;
    const still = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    if (!ease || still || !element.animate) return setOpen(false);
    const closing = element.animate(
      [
        { height: `${element.offsetHeight}px`, opacity: 1 },
        { height: 0, opacity: 0 },
      ],
      { duration: 240, easing: 'cubic-bezier(0.2, 0.8, 0.2, 1)', fill: 'forwards' }
    );
    closing.onfinish = () => setOpen(false);
    return () => closing.cancel();
  }, [show, ease]);

  return open ? (
    <div ref={box} className="overflow-hidden">
      {children}
    </div>
  ) : null;
}

// One entry on the run's rail: its tile, the line down to the next, and its body.
function Node({
  icon,
  last,
  selected,
  children,
}: {
  icon: React.ReactNode;
  last: boolean;
  selected: boolean;
  children: React.ReactNode;
}) {
  return (
    <div
      className={cn(
        'relative isolate flex gap-3',
        selected &&
          "before:bg-canvasSubtle before:absolute before:-inset-x-2 before:-top-1.5 before:bottom-2.5 before:-z-10 before:rounded-md before:content-['']"
      )}
    >
      <div className="flex w-7 shrink-0 flex-col items-center gap-1">
        {icon}
        {!last && (
          <span className="w-0.5 flex-1 rounded-[1px] bg-[rgb(var(--color-background-canvas-muted))]" />
        )}
      </div>
      <div className="flex min-w-0 flex-1 flex-col gap-2 pb-5 pt-1 text-sm">{children}</div>
    </div>
  );
}

export function RunCard({
  run,
  collapsed,
  onToggle,
  ...rows
}: {
  run: ThreadRun;
  collapsed: boolean;
  onToggle: () => void;
} & Rows) {
  const { selected, onSelect } = rows;
  const column = useMemo(() => nameColumn(rows.thread), [rows.thread]);
  const items = visibleItems(run, rows.matching, !!rows.scope);
  const shown = new Map<string, ThreadMessage | ThreadTurn>(items.map((item) => [item.key, item]));
  const entries = withGaps(visibleItems(run, undefined), (item) => shown.has(item.key));
  const first = run.items.find((item): item is ThreadMessage => item.kind === 'message');
  const runError =
    run.error && inScope(rows, run) && !turnsOf(run).some((turn) => turn.error === run.error);
  // A running turn or call already shows its ring.
  const waiting =
    run.status === 'RUNNING' &&
    inScope(rows, run) &&
    !turnsOf(run).some((turn) => turn.status === 'RUNNING' || turn.toolCalls.some(isRunning));
  const trigger = first && sender(first);

  return (
    <PanelCard>
      <div
        id={run.key}
        onClick={() => onSelect(run.key)}
        className={cn(
          'flex cursor-pointer flex-wrap items-center gap-x-2.5 gap-y-2 py-3 pl-4 pr-5',
          selected === run.key && 'bg-canvasSubtle',
          !collapsed && cn('border-b', hairline)
        )}
      >
        <div className="flex min-w-0 items-center gap-2.5">
          <Chevron
            open={!collapsed}
            label={collapsed ? 'Expand run' : 'Collapse run'}
            onClick={onToggle}
          />
          <button
            type="button"
            aria-pressed={selected === run.key}
            className={cn(
              'flex min-w-0 flex-wrap items-center gap-x-2.5 rounded text-left',
              focusRing
            )}
          >
            <StatusLabel status={run.status} />
            <span title={run.id} className="text-basis truncate font-mono text-sm">
              {shortId(run.id)}
            </span>
          </button>
        </div>
        <div className="ml-auto flex min-w-0 flex-wrap justify-end gap-x-4 gap-y-2 xl:gap-x-8">
          {first && (
            <Meta label="Triggered by" className="w-[120px] shrink-0">
              {trigger?.agent ? (
                <span className="font-mono" title={first.from}>
                  {trigger.agent}
                </span>
              ) : trigger?.eventId && rows.getEventHref ? (
                <a
                  href={rows.getEventHref(trigger.eventId)}
                  target="_blank"
                  rel="noreferrer"
                  title={`${first.from} ${trigger.eventId}`}
                  onClick={(event) => event.stopPropagation()}
                  className={cn('hover:text-link font-mono hover:underline', focusRing)}
                >
                  {shortId(trigger.eventId)}
                </a>
              ) : (
                <span className="font-mono" title={first.from}>
                  {shortId(trigger?.eventId ?? first.from)}
                </span>
              )}
            </Meta>
          )}
          <Meta label="Started" className="w-[60px] shrink-0">
            <time
              suppressHydrationWarning
              dateTime={new Date(run.startedAt).toISOString()}
              title={new Date(run.startedAt).toLocaleString()}
            >
              {ago(run.startedAt)}
            </time>
          </Meta>
          <Meta label="Turns" className="w-9 shrink-0">
            {turnsOf(run).length}
          </Meta>
          <Meta label="Duration" className="w-[60px] shrink-0">
            <span className="font-mono">{duration(run.endedAt - run.startedAt)}</span>
          </Meta>
        </div>
      </div>
      {!collapsed && (
        <div className="px-4 pt-4">
          {entries.map((entry, index) => {
            if ('hidden' in entry) {
              return (
                <GapRow
                  key={`${entry.where}:${index}`}
                  gap={entry}
                  unit="turn"
                  rows={rows}
                  className={cn('mb-3 ml-10', entry.where === 'before' && '-mt-2')}
                />
              );
            }
            const item = shown.get(entry.item.key) ?? entry.item;
            // The rail runs on only while more is coming.
            const last = item === items[items.length - 1] && !waiting;
            const from = item.kind === 'message' ? sender(item).agent : undefined;
            return item.kind === 'message' ? (
              <Node
                key={item.key}
                last={last}
                selected={selected === item.key}
                icon={<IconBox kind={from ? 'agent' : 'user'} size="medium" />}
              >
                <div id={item.key} className="flex items-baseline gap-2">
                  <span className={cn('text-basis', from ? 'font-mono' : 'font-medium')}>
                    {from ?? 'User'}
                  </span>
                  {!from && (
                    <span className="text-muted truncate font-mono text-xs">{item.from}</span>
                  )}
                </div>
                <button
                  type="button"
                  aria-pressed={selected === item.key}
                  onClick={() => onSelect(item.key)}
                  className={cn(
                    'text-basis max-w-full self-start whitespace-pre-wrap break-words rounded-lg px-3 py-2 text-left',
                    selected === item.key
                      ? 'bg-[rgb(var(--color-background-canvas-muted))]'
                      : 'bg-canvasSubtle',
                    focusRing
                  )}
                >
                  {replyText(item)}
                </button>
              </Node>
            ) : (
              <Node
                key={item.key}
                last={last}
                selected={selected === item.key}
                icon={<IconBox kind="agent" size="medium" filled />}
              >
                <button
                  type="button"
                  id={item.key}
                  aria-pressed={selected === item.key}
                  onClick={() => onSelect(item.key)}
                  className={cn(
                    'flex items-baseline gap-2 self-stretch rounded text-left',
                    focusRing
                  )}
                >
                  <span className="text-basis font-mono">{run.agent}</span>
                  <span className="text-muted text-xs">Turn {item.n}</span>
                  {item.status === 'RUNNING' && <StatusLabel status={item.status} />}
                </button>
                {item.text && (
                  <p className="text-basis whitespace-pre-wrap break-words">{item.text}</p>
                )}
                {item.error && <ErrorText error={item.error} />}
                {item.status === 'COMPLETED' &&
                  !item.text &&
                  !item.error &&
                  item.toolCalls.length === 0 && (
                    <p className="text-muted">The model returned no text.</p>
                  )}
                <Steps
                  turnKey={item.key}
                  calls={item.toolCalls}
                  all={turnsOf(run).find((turn) => turn.key === item.key)?.toolCalls ?? []}
                  together
                  depth={0}
                  rows={{ ...rows, column }}
                />
              </Node>
            );
          })}
          <Closing show={waiting} ease={run.status !== 'RUNNING'}>
            <div className="pb-4 pl-10">
              <Working starting={run.queued} />
            </div>
          </Closing>
          {runError && <ErrorText error={run.error!} className="pb-5 pl-10" />}
          {entries.length === 0 && !waiting && !runError && (
            <p className="text-muted pb-4 pl-10 text-sm">No turns.</p>
          )}
        </div>
      )}
    </PanelCard>
  );
}

function Meta({
  label,
  className,
  children,
}: {
  label: string;
  className: string;
  children: React.ReactNode;
}) {
  return (
    <div className={cn('flex min-w-0 flex-col gap-0.5', className)}>
      <span className="text-muted text-xs">{label}</span>
      <span className="text-basis truncate text-sm">{children}</span>
    </div>
  );
}
