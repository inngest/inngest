import { useState } from 'react';
import { cn } from '@inngest/components/utils/classNames';
import { Link } from '@tanstack/react-router';
import { toast } from 'sonner';

import { AgentIcon } from './AgentIcon';
import { CodeArea, type CodeTab } from './DetailsCode';
import { messageText } from './buildThread';
import { duration, focusRing, hairline, linkClass } from './primitives';
import {
  StatusLabel,
  ago,
  replyText,
  runWorkMs,
  sender,
  shortId,
  splitError,
  turnOutcome,
  turnsOf,
  worstStatus,
} from './threadShared';
import type { Thread, ThreadItem, ThreadRun, ThreadToolCall, ThreadTurn } from './threadTypes';

// A retry of a tool call, or a turn's parallel calls taken together. Both are
// items with a marker, so what holds a selection needs no other type.
type Extra = { attemptNumber?: number; group?: boolean };

type Json = Record<string, unknown>;
const record = (value: unknown): Json =>
  typeof value === 'object' && value !== null ? (value as Json) : {};

// The model's thinking, when the step kept any: blocks of the reply, or what the
// model function reported alongside it.
function reasoning(turn: ThreadTurn): string {
  const reported = record(record(turn.raw).details).reasoning;
  const content = record(record(turn.raw).message).content;
  if (!Array.isArray(content)) return typeof reported === 'string' ? reported : '';
  const blocks = content
    .map((block) => {
      const { type, thinking, text } = record(block);
      if (type === 'thinking' && typeof thinking === 'string') return thinking;
      if (type === 'reasoning' && typeof text === 'string') return text;
      return '';
    })
    .filter(Boolean)
    .join('\n\n');
  return blocks || (typeof reported === 'string' ? reported : '');
}

function modelName(turn: ThreadTurn): string | undefined {
  if (turn.model) return turn.model;
  const model = record(record(turn.raw).details).model;
  return typeof model === 'string' ? model : undefined;
}

// Dollars, only when every call that reported tokens also reported a price.
function threadCost(thread: Thread): number | undefined {
  let total = 0;
  let priced = 0;
  for (const run of thread.runs) {
    for (const turn of turnsOf(run)) {
      if (!turn.usage) continue;
      const usd = record(turn.raw).usd ?? turn.usage.usd;
      if (typeof usd !== 'number') return undefined;
      total += usd;
      priced++;
    }
  }
  return priced > 0 && !thread.truncated ? total : undefined;
}

const money = (usd: number) => (usd > 0 && usd < 0.01 ? '<$0.01' : `$${usd.toFixed(2)}`);

const runTime = (run: ThreadRun) => (run.queued ? '-' : duration(run.endedAt - run.startedAt));

function Pair({
  label,
  mono,
  children,
}: {
  label: string;
  mono?: boolean;
  children: React.ReactNode;
}) {
  return (
    <div className="flex min-w-0 flex-col gap-1">
      <span className="text-muted text-xs">{label}</span>
      <span className={cn('text-basis break-words text-sm', mono && 'font-mono')}>{children}</span>
    </div>
  );
}

const Two = ({ children }: { children: React.ReactNode }) => (
  <div className="flex gap-4 [&>*]:flex-1 [&>*]:basis-0">{children}</div>
);

const Rule = () => <div className={cn('shrink-0 border-t', hairline)} />;

const fieldLink = cn('hover:text-link block truncate hover:underline', focusRing);

const When = ({ at }: { at: number }) => (
  <span title={new Date(at).toLocaleString()}>{ago(at)}</span>
);

type Hrefs = {
  getRunHref: (runId: string) => string;
  getAgentHref: (functionSlug: string) => string;
  getEventHref: (eventId: string) => string;
  getThreadHref: (threadKey: string) => string;
};

function ThreadDetails({ thread, getAgentHref }: { thread: Thread } & Hrefs) {
  const agents = [...new Map(thread.runs.map((run) => [run.functionSlug, run])).values()];
  // The thread's own runs: a helper's turns are numbered in its own thread.
  const own = thread.runs.filter((run) => !run.nested);
  const lead = own[0]?.functionSlug;
  const cost = threadCost(thread);
  return (
    <>
      <Pair label="Thread ID" mono>
        {thread.key}
      </Pair>
      <Two>
        <Pair label="Status">
          <StatusLabel status={thread.status} />
        </Pair>
        <span />
      </Two>
      <Two>
        <Pair label="Started">
          <When at={thread.startedAt} />
        </Pair>
        <Pair label="Last activity">
          {thread.status === 'RUNNING' ? 'Now' : <When at={thread.lastActivityAt} />}
        </Pair>
      </Two>
      <Two>
        <Pair label="Runs">{own.length}</Pair>
        <Pair label="Turns">{own.reduce((total, run) => total + turnsOf(run).length, 0)}</Pair>
      </Two>
      <Two>
        <Pair label="Run time" mono>
          {duration(thread.runMs)}
        </Pair>
        {cost !== undefined ? (
          <Pair label="Cost" mono>
            {money(cost)}
          </Pair>
        ) : (
          <span />
        )}
      </Two>
      <Rule />
      <div className="flex flex-col gap-2">
        <span className="text-muted text-xs">Agents</span>
        {agents.map((run) => (
          <Link
            key={run.functionSlug}
            to={getAgentHref(run.functionSlug) as never}
            className={cn('flex min-w-0 items-center gap-2.5 rounded-md', focusRing)}
          >
            <span
              className={cn(
                'bg-canvasBase flex h-6 w-6 shrink-0 items-center justify-center rounded-md border shadow-[0_1px_2px_#0000000f]',
                hairline
              )}
            >
              <AgentIcon name="agent" className="h-3 w-3" />
            </span>
            <span className="text-basis truncate font-mono text-sm">{run.agent}</span>
            {run.functionSlug === lead && <span className="text-muted text-xs">Lead</span>}
          </Link>
        ))}
      </div>
    </>
  );
}

// What woke the run: the agent or event its message came from.
function Trigger({ run, getEventHref }: { run: ThreadRun } & Pick<Hrefs, 'getEventHref'>) {
  const message = run.items.find((i) => i.kind === 'message');
  if (message?.kind !== 'message') return null;
  const { agent, eventId } = sender(message);
  return (
    <Pair label="Triggered by" mono>
      {agent ? (
        <span title={message.from}>{agent}</span>
      ) : eventId ? (
        <a
          href={getEventHref(eventId)}
          target="_blank"
          rel="noreferrer"
          title={eventId}
          className={fieldLink}
        >
          {shortId(eventId)}
        </a>
      ) : (
        message.from
      )}
    </Pair>
  );
}

// An ID in full, copied by a click.
function CopyId({ id }: { id: string }) {
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(id);
      toast.success('Copied');
    } catch {
      toast.error('Failed to copy');
    }
  };
  return (
    <button
      type="button"
      title="Copy"
      onClick={copy}
      className={cn('hover:text-link break-all rounded text-left', focusRing)}
    >
      {id}
    </button>
  );
}

function RunDetailsView({ run, getRunHref, getEventHref }: { run: ThreadRun } & Hrefs) {
  return (
    <>
      <Pair label="Run ID" mono>
        <CopyId id={run.id} />
      </Pair>
      <Two>
        <Pair label="Status">
          <StatusLabel status={run.status} />
        </Pair>
        <Pair label="Duration" mono>
          {runTime(run)}
        </Pair>
      </Two>
      <Two>
        <Pair label="Started">{run.queued ? '-' : <When at={run.startedAt} />}</Pair>
        <Pair label="Turns">{turnsOf(run).length}</Pair>
      </Two>
      <Two>
        <Trigger run={run} getEventHref={getEventHref} />
        <Pair label="Agent" mono>
          {run.agent}
        </Pair>
      </Two>
      {run.error && (
        <>
          <Rule />
          <Pair label="Error">
            <span className="whitespace-pre-wrap">{run.error}</span>
          </Pair>
        </>
      )}
      <a
        href={getRunHref(run.id)}
        target="_blank"
        rel="noreferrer"
        className={cn('self-start text-sm', linkClass)}
      >
        Open run
      </a>
    </>
  );
}

function RunLink({ runId, getRunHref }: { runId: string } & Pick<Hrefs, 'getRunHref'>) {
  return (
    <a
      href={getRunHref(runId)}
      target="_blank"
      rel="noreferrer"
      title={runId}
      className={fieldLink}
    >
      {shortId(runId)}
    </a>
  );
}

function TurnDetails({
  turn,
  run,
  thread,
  ...hrefs
}: { turn: ThreadTurn; run?: ThreadRun; thread: Thread } & Hrefs) {
  const outcome = turnOutcome(thread, turn);
  // Without calls the turn is the model call, and its duration says it all.
  const modelTime = turn.toolCalls.length > 0 && (
    <Pair label="Model time" mono>
      {duration(turn.endedAt - turn.startedAt)}
    </Pair>
  );
  const model = modelName(turn);
  const thought = reasoning(turn);
  return (
    <>
      <Pair label="Turn">{turn.n}</Pair>
      <Two>
        <Pair label="Agent" mono>
          {run?.agent}
        </Pair>
        <Pair label="Run" mono>
          <RunLink runId={turn.runId} {...hrefs} />
        </Pair>
      </Two>
      <Two>
        <Pair label="Status">
          <StatusLabel status={outcome.status} />
        </Pair>
        <Pair label="Duration" mono>
          {duration(outcome.ms)}
        </Pair>
      </Two>
      {model ? (
        <Two>
          <Pair label="Model" mono>
            {model}
          </Pair>
          {modelTime || <span />}
        </Two>
      ) : (
        modelTime
      )}
      {turn.usage && (
        <Pair label="Tokens">
          {(turn.usage.input ?? 0).toLocaleString('en-US')} in &nbsp;|&nbsp;{' '}
          {(turn.usage.output ?? 0).toLocaleString('en-US')} out
        </Pair>
      )}
      {thought && (
        <>
          <Rule />
          <Pair label="Agent reasoning">
            <span className="whitespace-pre-wrap">{thought}</span>
          </Pair>
        </>
      )}
    </>
  );
}

// What a started agent sent back: the message in this thread from the child's
// thread, else the last thing it said.
function returned(thread: Thread, call: ThreadToolCall, children: ThreadRun[]): string {
  const last = children[children.length - 1];
  if (call.status === 'FAILED') {
    // A started agent that failed leaves the reason on its run or its last turn.
    const why =
      last &&
      (last.error ??
        turnsOf(last)
          .reverse()
          .find((turn) => turn.error)?.error);
    return `Nothing. ${call.error ?? why ?? ''}`.trim();
  }
  if (!last) return '';
  if (children.some((run) => run.status === 'RUNNING')) return 'Still running.';
  if (last.status !== 'COMPLETED') return `Nothing. ${last.error ?? ''}`.trim();
  for (const run of thread.runs) {
    if (run.threadKey === last.threadKey) continue;
    for (const item of run.items) {
      if (item.kind !== 'message') continue;
      const from = record(record(record(item.raw).data).from);
      if ((from.key ?? from.thread) === last.threadKey) return replyText(item);
    }
  }
  return [...turnsOf(last)].reverse().find((turn) => turn.text)?.text ?? '';
}

function AgentCallDetails({
  call,
  thread,
  run,
  ...hrefs
}: { call: ThreadToolCall; thread: Thread; run?: ThreadRun } & Hrefs) {
  const children = thread.runs.filter((r) => call.childRunIds.includes(r.id));
  const child = children[0];
  const steps = children.reduce(
    (total, r) => total + turnsOf(r).reduce((sum, turn) => sum + turn.toolCalls.length, 0),
    0
  );
  const sent = messageText(record(call.input).input ?? call.input);
  const back = returned(thread, call, children);
  return (
    <>
      <Pair label="Agent" mono>
        {child?.agent ?? call.agentAddress?.split('/').pop()}
      </Pair>
      <Two>
        <Pair label="Status">
          <StatusLabel status={call.status} />
        </Pair>
        <Pair label="Duration" mono>
          {duration(
            children.length > 0
              ? children.reduce((total, r) => total + runWorkMs(r), 0)
              : call.workMs
          )}
        </Pair>
      </Two>
      <Two>
        <Pair label="Called by" mono>
          {run?.agent}
        </Pair>
        <Pair label="Turn">{call.turn}</Pair>
      </Two>
      <Two>
        {child && <Pair label="Steps">{steps}</Pair>}
        <Pair label="Run" mono>
          <RunLink runId={call.runId} {...hrefs} />
        </Pair>
      </Two>
      <Rule />
      <Pair label="Sent">
        <span className="whitespace-pre-wrap">{sent}</span>
      </Pair>
      {back && (
        <Pair label="Returned">
          <span className="whitespace-pre-wrap">{back}</span>
        </Pair>
      )}
      {child && child.threadKey !== thread.key && (
        <Link
          to={hrefs.getThreadHref(child.threadKey) as never}
          className={cn('self-start text-sm no-underline', linkClass)}
        >
          Open nested thread
        </Link>
      )}
    </>
  );
}

function ToolDetails({
  call,
  run,
  attemptNumber,
  ...hrefs
}: { call: ThreadToolCall; run?: ThreadRun; attemptNumber?: number } & Hrefs) {
  const attempt = attemptNumber === undefined ? undefined : call.attempts[attemptNumber];
  const status = attempt?.status ?? call.status;
  const calledBy = (
    <Pair label="Called by" mono>
      {run?.agent}
    </Pair>
  );
  const time = (
    <Pair label="Duration" mono>
      {duration(attempt ? attempt.endedAt - attempt.startedAt : call.workMs)}
    </Pair>
  );
  const state = (
    <Pair label="Status">
      <StatusLabel status={status} />
    </Pair>
  );

  if (attempt && attemptNumber !== undefined) {
    return (
      <>
        <Pair label="Step" mono>
          {call.name}
        </Pair>
        <Two>
          <Pair label="Attempt">
            {attemptNumber + 1} of {call.attempts.length}
          </Pair>
          {state}
        </Two>
        <Two>
          {calledBy}
          {time}
        </Two>
      </>
    );
  }
  return (
    <>
      <Pair label="Tool" mono>
        {call.name}
      </Pair>
      <Two>
        {state}
        {time}
      </Two>
      <Two>
        {calledBy}
        <Pair label="Turn">{call.turn}</Pair>
      </Two>
      <Two>
        <Pair label="Attempts">{Math.max(call.attempts.length, 1)}</Pair>
        <Pair label="Run" mono>
          <RunLink runId={call.runId} {...hrefs} />
        </Pair>
      </Two>
    </>
  );
}

// The agents one turn started together, which the conversation shows as a row.
function GroupDetails({
  turn,
  run,
  thread,
}: {
  turn: ThreadTurn;
  run?: ThreadRun;
  thread: Thread;
}) {
  const calls = turn.toolCalls.filter((call) => call.agentAddress);
  const status = worstStatus(calls.map((call) => call.status));
  // They run side by side, so the longest is how long the turn waited.
  const ms = Math.max(
    0,
    ...calls.map((call) => {
      const children = thread.runs.filter((r) => call.childRunIds.includes(r.id));
      return children.length > 0
        ? children.reduce((total, r) => total + runWorkMs(r), 0)
        : call.workMs;
    })
  );
  return (
    <>
      <Pair label="Step">Asked {calls.length} agents</Pair>
      <Two>
        <Pair label="Status">
          <StatusLabel status={status} />
        </Pair>
        <Pair label="Duration" mono>
          {duration(ms)}
        </Pair>
      </Two>
      <Two>
        <Pair label="Called by" mono>
          {run?.agent}
        </Pair>
        <Pair label="Turn">{turn.n}</Pair>
      </Two>
      <Pair label="Agents" mono>
        {calls.map((call) => call.agentAddress?.split('/').pop()).join(', ')}
      </Pair>
    </>
  );
}

// The code under the fields: what a tool was given and gave back, or why a turn
// failed.
function codeTabs(item: ThreadItem & Extra): CodeTab[] {
  if (item.group) return [];
  if (item.kind === 'tool') {
    if (item.agentAddress) return [];
    const attempt =
      item.attemptNumber === undefined ? undefined : item.attempts[item.attemptNumber];
    const error = attempt ? attempt.error : item.error;
    const failed = attempt ? attempt.status === 'FAILED' : item.status === 'FAILED';
    return [
      error && (failed || item.output === undefined)
        ? { id: 'Error', value: error }
        : { id: 'Output', value: item.output },
      { id: 'Input', value: item.input },
    ];
  }
  if (item.kind === 'turn' && item.error) {
    return [
      { id: 'Error', value: splitError(item.error).json ?? item.error },
      { id: 'Raw', value: item.raw },
    ];
  }
  if (item.kind === 'message') return [{ id: 'Event', value: item.raw }];
  return [];
}

function ItemFields({
  item,
  thread,
  ...hrefs
}: { item: ThreadItem & Extra; thread: Thread } & Hrefs) {
  const run = item.kind === 'run' ? item : thread.runs.find((r) => r.id === item.runId);
  if (item.kind === 'run') return <RunDetailsView run={item} {...hrefs} />;
  if (item.kind === 'turn') {
    if (item.group) return <GroupDetails turn={item} run={run} thread={thread} />;
    return <TurnDetails turn={item} run={run} thread={thread} {...hrefs} />;
  }
  if (item.kind === 'message') {
    return (
      <>
        <Pair label="Message from" mono>
          {item.from}
        </Pair>
        <Two>
          <Pair label="Received">
            <When at={item.at} />
          </Pair>
          <Pair label="Run" mono>
            <RunLink runId={item.runId} {...hrefs} />
          </Pair>
        </Two>
      </>
    );
  }
  if (item.agentAddress && item.attemptNumber === undefined) {
    return <AgentCallDetails call={item} thread={thread} run={run} {...hrefs} />;
  }
  return <ToolDetails call={item} run={run} attemptNumber={item.attemptNumber} {...hrefs} />;
}

// The rail on the right of a thread and the panel it opens. No `item` means the
// thread itself.
export function Details({
  item,
  thread,
  open,
  onOpenChange,
  getRunHref,
  getAgentHref = (slug) => `/agents/${encodeURIComponent(slug)}`,
  getEventHref = (id) => `/event?eventID=${encodeURIComponent(id)}`,
  getThreadHref = (key) => `/threads/${encodeURIComponent(key)}`,
}: {
  item?: ThreadItem & Extra;
  thread: Thread;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  getRunHref: (runId: string) => string;
  getAgentHref?: (functionSlug: string) => string;
  getEventHref?: (eventId: string) => string;
  getThreadHref?: (threadKey: string) => string;
  onClose?: () => void;
}) {
  // Unset until the reader picks, so each tab has its own default.
  const [wrap, setWrap] = useState<boolean>();
  const hrefs = { getRunHref, getAgentHref, getEventHref, getThreadHref };
  const tabs = item ? codeTabs(item) : [];
  return (
    <>
      {open && (
        <aside
          aria-label="Details"
          className={cn('flex w-72 shrink-0 flex-col border-l xl:w-80', hairline)}
        >
          <div key={item?.key ?? 'thread'} className="flex min-h-0 flex-1 flex-col overflow-auto">
            <div className="flex shrink-0 flex-col gap-5 px-5 pb-5 pt-4">
              <h2 className="text-basis text-base font-medium">Details</h2>
              {item ? (
                <ItemFields item={item} thread={thread} {...hrefs} />
              ) : (
                <ThreadDetails thread={thread} {...hrefs} />
              )}
            </div>
            {tabs.length > 0 && <CodeArea tabs={tabs} wrap={wrap} onWrap={setWrap} />}
          </div>
        </aside>
      )}
      <div className={cn('w-16 shrink-0 border-l px-0.5 py-3', hairline)}>
        <button
          type="button"
          aria-pressed={open}
          onClick={() => onOpenChange(!open)}
          className={cn(
            'text-subtle hover:bg-canvasSubtle aria-pressed:bg-canvasSubtle flex w-full cursor-pointer flex-col items-center gap-1 rounded-md py-2 text-xs',
            focusRing
          )}
        >
          <AgentIcon name="info" className="h-[18px] w-[18px]" />
          Details
        </button>
      </div>
    </>
  );
}

export function findItem(thread: Thread, key: string | undefined): ThreadItem | undefined {
  if (!key) return undefined;
  for (const run of thread.runs) {
    if (run.key === key) return run;
    for (const item of run.items) {
      if (item.key === key) return item;
      if (item.kind !== 'turn') continue;
      if (key === `${item.key}:group`) return { ...item, key, group: true } as ThreadTurn & Extra;
      for (const call of item.toolCalls) {
        if (call.key === key) return call;
        const n = call.attempts.findIndex((_, i) => key === `${call.key}:attempt:${i}`);
        if (n !== -1) return { ...call, key, attemptNumber: n } as ThreadToolCall & Extra;
      }
    }
  }
  return undefined;
}
