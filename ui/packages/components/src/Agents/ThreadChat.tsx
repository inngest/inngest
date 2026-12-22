import { useEffect, useRef, useState } from 'react';
import { StatusDot } from '@inngest/components/Status/StatusDot';
import { cn } from '@inngest/components/utils/classNames';
import { RiArrowDownSLine, RiArrowRightSLine } from '@remixicon/react';

import { messageText } from './buildThread';
import { IconBox, duration } from './primitives';
import { ErrorText, StatusLabel, Working, runWorkMs, summary, turnsOf } from './threadParts';
import type { ItemStatus, Thread, ThreadRun, ThreadToolCall } from './threadTypes';

// Rows rise in a few at a time when a thread is opened, and one at a time as
// they arrive after that.
const motion = `
@keyframes agents-row-rise { from { opacity: 0; transform: translateY(10px); } }
@keyframes agents-row-hit {
  0%, 35% { background: rgb(var(--color-background-canvas-muted) / 1); }
  100% { background: transparent; }
}
.agents-row-rise { animation: agents-row-rise 460ms cubic-bezier(0.2, 0.8, 0.2, 1) both; }
.agents-row-new { animation: agents-row-rise 240ms ease-out both; }
.agents-row-hit { animation: agents-row-hit 1.4s ease-out; }
@media (prefers-reduced-motion: reduce) {
  .agents-row-rise, .agents-row-new, .agents-row-hit { animation: none; }
}
`;

const clock = (at: number) =>
  new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });

type Selection = { selected: string | undefined; onSelect: (key: string) => void };

// The chat row that stands for what a run is doing now.
export const workingKey = (runKey: string) => `${runKey}:working`;

// `anchors` are the keys of things the row stands in for: a turn that only
// used tools has no row of its own, and nor does a run.
type Row = { anchors?: string[] } & (
  | { kind: 'message'; key: string; from: string; text: string; at: number }
  | {
      kind: 'turn';
      key: string;
      agent: string;
      n: number;
      at: number;
      status: ItemStatus;
      text: string;
      error?: string;
    }
  | { kind: 'tools'; key: string; agent: string; calls: ThreadToolCall[] }
  | { kind: 'start'; key: string; agent: string; call: ThreadToolCall }
  | { kind: 'working'; key: string; agent: string; starting: boolean }
  | { kind: 'error'; key: string; error: string }
);

// A run as chat rows: what it was sent, what its agent said each turn, the
// tools a turn used folded into one card, and a card per agent it started.
function rowsOf(run: ThreadRun): Row[] {
  const rows: Row[] = [];
  for (const item of run.items) {
    const before = rows.length;
    if (item.kind === 'message') {
      rows.push({
        kind: 'message',
        key: item.key,
        from: item.from,
        text: item.text,
        at: item.at,
      });
      continue;
    }
    if (item.text || item.error || item.toolCalls.length === 0) {
      rows.push({
        kind: 'turn',
        key: item.key,
        agent: run.agent,
        n: item.n,
        at: item.startedAt,
        status: item.status,
        text: item.text,
        error: item.error,
      });
    }
    let tools: ThreadToolCall[] = [];
    const flush = () => {
      const first = tools[0];
      if (first)
        rows.push({ kind: 'tools', key: `${first.key}:group`, agent: run.agent, calls: tools });
      tools = [];
    };
    for (const call of item.toolCalls) {
      if (!call.agentAddress) {
        tools.push(call);
        continue;
      }
      flush();
      rows.push({ kind: 'start', key: call.key, agent: run.agent, call });
    }
    flush();
    const row = rows[before];
    if (row && row.key !== item.key) row.anchors = [item.key];
  }
  if (run.status === 'RUNNING')
    rows.push({
      kind: 'working',
      key: workingKey(run.key),
      agent: run.agent,
      starting: run.queued,
    });
  if (run.error && !turnsOf(run).some((turn) => turn.error === run.error)) {
    rows.push({ kind: 'error', key: `${run.key}:error`, error: run.error });
  }
  const first = rows[0];
  if (first) first.anchors = [run.key, ...(first.anchors ?? [])];
  return rows;
}

function Said({
  agent,
  meta,
  children,
}: {
  agent: string;
  meta?: React.ReactNode;
  children: React.ReactNode;
}) {
  return (
    <div className="flex items-start gap-3">
      <IconBox kind="agent" filled />
      <div className="flex min-w-0 flex-1 flex-col gap-1">
        <div className="flex h-6 items-baseline gap-2">
          <span className="text-basis font-mono text-sm">{agent}</span>
          {meta}
        </div>
        {children}
      </div>
    </div>
  );
}

function ToolGroup({
  agent,
  calls,
  selected,
  onSelect,
}: { agent: string; calls: ThreadToolCall[] } & Selection) {
  const failed = calls.some((call) => call.status === 'FAILED');
  const running = calls.some((call) => call.status === 'RUNNING');
  const [open, setOpen] = useState(failed);
  // Selecting a call opens the group, which can still be closed after that.
  const holdsSelected = calls.some((call) => call.key === selected);
  useEffect(() => {
    if (holdsSelected) setOpen(true);
  }, [holdsSelected, selected]);
  const first = calls[0];
  const label = running
    ? `${agent} is using ${calls.length === 1 && first ? first.name : 'tools'}`
    : `${agent} used ${calls.length === 1 && first ? first.name : `${calls.length} tools`}`;

  return (
    <div className="pl-9">
      <div className={cn('rounded-md border', failed ? 'border-error' : 'border-subtle')}>
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen(!open)}
          className="hover:bg-canvasSubtle flex w-full items-center gap-3 rounded-md px-3 py-2 text-left"
        >
          <IconBox kind="tool" size="small" failed={failed} />
          <span
            className={cn('min-w-0 flex-1 truncate text-sm', failed ? 'text-error' : 'text-basis')}
          >
            {label}
          </span>
          <span className="text-muted shrink-0 font-mono text-xs">
            {duration(calls.reduce((total, call) => total + call.workMs, 0))}
          </span>
          {open ? (
            <RiArrowDownSLine className="text-muted h-4 w-4" />
          ) : (
            <RiArrowRightSLine className="text-muted h-4 w-4" />
          )}
        </button>
        {/* Closed, the calls still need somewhere for the timeline to scroll to. */}
        {!open && calls.map((call) => <span key={call.key} id={call.key} />)}
        {open && (
          <div className="border-subtle border-t px-1 py-1">
            {calls.map((call) => (
              <button
                key={call.key}
                id={call.key}
                type="button"
                onClick={() => onSelect(call.key)}
                className={cn(
                  'hover:bg-canvasSubtle flex w-full items-center gap-3 rounded px-2 py-1.5 text-left',
                  selected === call.key && 'bg-canvasSubtle agents-row-hit'
                )}
              >
                <StatusDot status={call.status} size="small" />
                <span
                  className={cn(
                    'w-36 shrink-0 truncate font-mono text-sm',
                    call.status === 'FAILED' ? 'text-error' : 'text-basis'
                  )}
                >
                  {call.name}
                </span>
                <span className="text-subtle min-w-0 flex-1 truncate text-sm">{summary(call)}</span>
                {call.attempts.length > 1 && (
                  <span className="text-warning shrink-0 text-xs">
                    {call.attempts.length} attempts
                  </span>
                )}
                <span className="text-muted shrink-0 font-mono text-xs">
                  {duration(call.workMs)}
                </span>
              </button>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}

// An agent started by another: its brief, and what its own thread came to.
// Opening it narrows the page to that thread.
function StartCard({
  agent,
  call,
  thread,
  selected,
  onSelect,
  onOpenThread,
}: {
  agent: string;
  call: ThreadToolCall;
  thread: Thread;
  onOpenThread?: (threadKey: string) => void;
} & Selection) {
  const runs = thread.runs.filter((run) => call.childRunIds.includes(run.id));
  const threadKey = runs[0]?.threadKey;
  const name = call.agentAddress?.split('/').pop() ?? call.name;
  const status: ItemStatus = runs.some((run) => run.status === 'RUNNING')
    ? 'RUNNING'
    : runs.some((run) => run.status === 'FAILED')
    ? 'FAILED'
    : runs.some((run) => run.status === 'CANCELLED')
    ? 'CANCELLED'
    : call.status;
  const turns = runs.flatMap(turnsOf);
  const last = [...turns].reverse().find((turn) => turn.text)?.text;
  const brief = messageText((call.input as { input?: unknown } | undefined)?.input ?? call.input);
  const open = threadKey && onOpenThread ? () => onOpenThread(threadKey) : undefined;

  return (
    <div className="pl-9">
      <button
        type="button"
        id={call.key}
        onClick={open ?? (() => onSelect(call.key))}
        className={cn(
          'bg-canvasSubtle hover:bg-canvasMuted group flex w-full flex-col gap-2 rounded-md border px-3 py-2.5 text-left',
          status === 'FAILED' ? 'border-error' : 'border-subtle',
          selected === call.key && 'agents-row-hit'
        )}
      >
        <span className="flex items-center gap-3">
          <IconBox kind="agent" size="small" failed={status === 'FAILED'} />
          <span className="text-basis min-w-0 flex-1 truncate text-sm">
            <span className="font-mono">{agent}</span> started{' '}
            <span className="font-mono">{name}</span>
          </span>
          <StatusLabel status={status} />
        </span>
        {call.error ? (
          <span className="text-error text-sm">{call.error}</span>
        ) : (
          brief && <span className="text-subtle line-clamp-2 text-sm">{brief}</span>
        )}
        {runs.length > 0 && (
          <span className="border-subtle flex items-center gap-2 border-t pt-2 text-xs">
            <span className="text-basis shrink-0">
              {turns.length} {turns.length === 1 ? 'turn' : 'turns'}
            </span>
            <span className="text-muted shrink-0 font-mono">
              {duration(runs.reduce((total, run) => total + runWorkMs(run), 0))}
            </span>
            {last && <span className="text-muted min-w-0 flex-1 truncate">{last}</span>}
            {open && (
              <span className="text-link ml-auto flex shrink-0 items-center group-hover:underline">
                Open thread
                <RiArrowRightSLine className="h-4 w-4" />
              </span>
            )}
          </span>
        )}
      </button>
    </div>
  );
}

type Props = {
  thread: Thread;
  // The runs whose conversation this is: the thread's own, or those of the
  // agent thread the page is narrowed to.
  runs: ThreadRun[];
  onOpenThread?: (threadKey: string) => void;
} & Selection;

export function ThreadChat({ thread, runs, selected, onSelect, onOpenThread }: Props) {
  const rows = runs.flatMap(rowsOf);
  const known = useRef<Set<string> | undefined>(undefined);
  const [entering, setEntering] = useState(true);
  useEffect(() => {
    const timer = setTimeout(() => setEntering(false), 1300);
    return () => clearTimeout(timer);
  }, []);
  const fresh = new Set(
    known.current ? rows.filter((row) => !known.current?.has(row.key)).map((row) => row.key) : []
  );
  useEffect(() => {
    known.current = new Set(rows.map((row) => row.key));
  });

  if (rows.length === 0) {
    return <p className="text-muted px-4 py-10 text-center text-sm">Nothing said yet.</p>;
  }

  return (
    <div className="mx-auto flex w-full max-w-[860px] flex-col gap-4 px-4 py-5">
      <style>{motion}</style>
      {rows.map((row, index) => {
        const fromEnd = rows.length - 1 - index;
        const rise = entering && fromEnd < 9;
        return (
          <div
            key={row.key}
            className={cn(
              'rounded-md',
              selected && row.anchors?.includes(selected) && 'agents-row-hit',
              rise ? 'agents-row-rise' : fresh.has(row.key) && 'agents-row-new'
            )}
            style={rise ? { animationDelay: `${60 + (8 - fromEnd) * 50}ms` } : undefined}
          >
            {row.anchors?.map((key) => (
              <span key={key} id={key} />
            ))}
            {row.kind === 'message' ? (
              <div id={row.key} className="flex flex-col items-end gap-1">
                <span className="text-muted font-mono text-xs">
                  {row.from} · {clock(row.at)}
                </span>
                <button
                  type="button"
                  onClick={() => onSelect(row.key)}
                  className={cn(
                    'bg-canvasMuted hover:bg-canvasSubtle text-basis max-w-[560px] whitespace-pre-wrap rounded-2xl px-3.5 py-2 text-left text-sm',
                    selected === row.key && 'ring-contrast ring-1'
                  )}
                >
                  {row.text}
                </button>
              </div>
            ) : row.kind === 'turn' ? (
              <button
                type="button"
                id={row.key}
                onClick={() => onSelect(row.key)}
                className={cn(
                  'hover:bg-canvasSubtle -mx-2 block w-[calc(100%+1rem)] rounded-md px-2 py-1 text-left',
                  selected === row.key && 'bg-canvasSubtle agents-row-hit'
                )}
              >
                <Said
                  agent={row.agent}
                  meta={
                    <>
                      <span className="text-muted text-xs">
                        Turn {row.n} · {clock(row.at)}
                      </span>
                      {row.status === 'RUNNING' && <StatusLabel status={row.status} />}
                    </>
                  }
                >
                  {row.text && (
                    <span className="text-basis block whitespace-pre-wrap text-sm leading-relaxed">
                      {row.text}
                    </span>
                  )}
                  {row.error && <ErrorText error={row.error} />}
                </Said>
              </button>
            ) : row.kind === 'tools' ? (
              <ToolGroup
                agent={row.agent}
                calls={row.calls}
                selected={selected}
                onSelect={onSelect}
              />
            ) : row.kind === 'start' ? (
              <StartCard
                agent={row.agent}
                call={row.call}
                thread={thread}
                selected={selected}
                onSelect={onSelect}
                onOpenThread={onOpenThread}
              />
            ) : row.kind === 'working' ? (
              <div id={row.key}>
                <Said agent={row.agent}>
                  <Working starting={row.starting} />
                </Said>
              </div>
            ) : (
              <div className="pl-9">
                <ErrorText error={row.error} />
              </div>
            )}
          </div>
        );
      })}
    </div>
  );
}
