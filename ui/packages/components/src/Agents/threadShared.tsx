import { cn } from '@inngest/components/utils/classNames';

import { messageText, startedKey } from './buildThread';
import { StatusLabel as BaseStatusLabel } from './primitives';
import type {
  ItemStatus,
  Thread,
  ThreadMessage,
  ThreadRun,
  ThreadToolCall,
  ThreadTurn,
} from './threadTypes';

export const statusLabel: Record<ItemStatus, string> = {
  COMPLETED: 'Completed',
  FAILED: 'Failed',
  CANCELLED: 'Cancelled',
  RUNNING: 'Running',
};

export function StatusLabel({ status }: { status: ItemStatus }) {
  return (
    <BaseStatusLabel
      status={status}
      label={statusLabel[status]}
      // Cancelled has no colour of its own.
      className={cn('text-sm', status === 'CANCELLED' && 'text-basis')}
    />
  );
}

// What became of several things: the worst of their statuses.
export function worstStatus(statuses: ItemStatus[]): ItemStatus {
  return (
    (['FAILED', 'RUNNING', 'CANCELLED'] as const).find((status) => statuses.includes(status)) ??
    'COMPLETED'
  );
}

// The whole turn: the model call and everything it called, the agents it
// started and theirs included.
export function turnOutcome(thread: Thread, turn: ThreadTurn): { status: ItemStatus; ms: number } {
  const byId = new Map(thread.runs.map((run) => [run.id, run]));
  const seen = new Set<string>();
  let end = turn.endedAt;
  const reach = (call: ThreadToolCall) => {
    end = Math.max(end, call.endedAt);
    for (const id of call.childRunIds) {
      const run = byId.get(id);
      if (!run || seen.has(id)) continue;
      seen.add(id);
      end = Math.max(end, run.endedAt);
      turnsOf(run).forEach((child) => child.toolCalls.forEach(reach));
    }
  };
  turn.toolCalls.forEach(reach);
  return {
    status: worstStatus([turn.status, ...turn.toolCalls.map((call) => call.status)]),
    ms: end - turn.startedAt,
  };
}

export type Selection = { selected: string | undefined; onSelect: (key: string) => void };

export type Filters = { status: string; agent: string; tool: string; search: string };
export const noFilters: Filters = { status: '', agent: '', tool: '', search: '' };

export function turnsOf(run: ThreadRun): ThreadTurn[] {
  return run.items.filter((item): item is ThreadTurn => item.kind === 'turn');
}

// One line saying what a tool call did, from its real input and output.
export function summary(call: ThreadToolCall): string {
  if (call.error) return call.error;
  if (call.agentAddress) {
    const input = call.input as { input?: unknown } | undefined;
    return messageText(input?.input ?? call.input);
  }
  // Its input stands in only until the result is there.
  const result = call.status === 'RUNNING' ? call.output ?? call.input : call.output;
  return result === undefined || result === null ? '' : compact(result);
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

// "4m ago", short enough for the run header's fixed column.
export function ago(at: number, now = Date.now()): string {
  const seconds = Math.max(Math.round((now - at) / 1000), 0);
  if (seconds < 5) return 'Now';
  if (seconds < 60) return `${seconds}s ago`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ago`;
  if (seconds < 86_400) return `${Math.floor(seconds / 3600)}h ago`;
  return `${Math.floor(seconds / 86_400)}d ago`;
}

// A started agent's thread key runs to 100 characters: keep who and which run.
export function shortThreadKey(key: string): string {
  return key.length > 56 ? `${key.slice(0, 34)}…${key.slice(-14)}` : key;
}

// The agent a started thread belongs to, out of `<app>/<agent>:<run>.<n>...`.
export function helperName(key: string): string | undefined {
  return startedKey.test(key) ? /^[^:/]+\/([^:]+):/.exec(key)?.[1] : undefined;
}

// ULIDs made close together share a start, so both ends are kept.
export const shortId = (id: string) =>
  id.length === 26 ? `${id.slice(0, 8)}…${id.slice(-4)}` : id;

// What a message came from: the event it was, or the agent that sent it.
export function sender(message: ThreadMessage): { eventId?: string; agent?: string } {
  const raw = message.raw as { id?: unknown; data?: { from?: { address?: unknown } } } | null;
  const address = raw?.data?.from?.address;
  const id = raw?.id;
  return {
    eventId: typeof id === 'string' && /^[0-9A-Z]{26}$/.test(id) ? id : undefined,
    agent: typeof address === 'string' ? address.split('/').pop() : undefined,
  };
}

// An agent that ended with nothing to say sends only the envelope: not worth
// printing as JSON.
export function replyText(message: ThreadMessage): string {
  const data = (message.raw as { data?: Record<string, unknown> } | null)?.data;
  if (typeof data?.outcome !== 'string') return message.text;
  const envelope = ['agent', 'error', 'from', 'messageIds', 'outcome', 'thread', '::agents'];
  if (!Object.keys(data).every((key) => envelope.includes(key))) return message.text;
  const why = typeof data.error === 'string' ? `. ${data.error}` : '';
  return `No reply (${data.outcome})${why}`;
}

// The keys the details panel resolves; `index` is the attempt's place in the list.
export const attemptKey = (call: ThreadToolCall, index: number) => `${call.key}:attempt:${index}`;

export const groupKey = (turnKey: string) => `${turnKey}:group`;

export type Step =
  | { kind: 'call'; call: ThreadToolCall }
  | { kind: 'group'; calls: ThreadToolCall[] };

// Agents one turn started together share a row, where the first of them was.
export function stepsOf(calls: ThreadToolCall[]): Step[] {
  const agents = calls.filter((call) => call.agentAddress);
  if (agents.length < 2) return calls.map((call) => ({ kind: 'call', call }));
  return calls.flatMap((call): Step[] => {
    if (!call.agentAddress) return [{ kind: 'call', call }];
    return call === agents[0] ? [{ kind: 'group', calls: agents }] : [];
  });
}

// The run card and the rows that have to be open for `key` to be on screen.
export function pathTo(thread: Thread, key: string): { runId: string; open: string[] } | undefined {
  const target = key.replace(/:attempt:\d+$/, '');
  const byId = new Map(thread.runs.map((run) => [run.id, run]));
  const seen = new Set<string>();

  const search = (run: ThreadRun): string[] | undefined => {
    if (seen.has(run.id)) return undefined;
    seen.add(run.id);
    if (run.key === target) return [];
    for (const item of run.items) {
      if (item.key === target) return [];
      if (item.kind !== 'turn') continue;
      if (groupKey(item.key) === target) return [];
      const grouped = item.toolCalls.filter((call) => call.agentAddress).length > 1;
      for (const call of item.toolCalls) {
        const group = grouped && call.agentAddress ? [groupKey(item.key)] : [];
        // An attempt is inside its call's row, so that has to be open too.
        if (call.key === target) return key === target ? group : [...group, call.key];
        for (const id of call.childRunIds) {
          const child = byId.get(id);
          const inside = child && search(child);
          if (inside) return [...group, call.key, ...inside];
        }
      }
    }
    return undefined;
  };

  for (const run of thread.runs.filter((r) => !r.parentRunId)) {
    const open = search(run);
    if (open) return { runId: run.id, open };
  }
  return undefined;
}

// Where a failed thread went wrong: the last failed step, however deep.
export function findFailure(thread: Thread): { key: string; error: string } | undefined {
  if (thread.status !== 'FAILED') return undefined;
  const byId = new Map(thread.runs.map((run) => [run.id, run]));
  const seen = new Set<string>();

  const within = (run: ThreadRun): { key: string; error?: string } => {
    seen.add(run.id);
    // A turn that only reports an error usually follows the call that caused it.
    let reported: { key: string; error: string } | undefined;
    for (const turn of [...turnsOf(run)].reverse()) {
      if (turn.error) {
        reported ??= { key: turn.key, error: turn.error };
        if (turn.toolCalls.length === 0) continue;
      }
      // A call that reports a failed child back resolves fine, so look at both.
      const failedChild = (c: ThreadToolCall) =>
        c.childRunIds
          .map((id) => byId.get(id))
          .reverse()
          .find((r) => r && r.status === 'FAILED' && !seen.has(r.id));
      const call = [...turn.toolCalls]
        .reverse()
        .find((c) => c.status === 'FAILED' || failedChild(c));
      if (!call) {
        if (turn.error) break;
        continue;
      }
      const child = failedChild(call);
      if (child) {
        const deeper = within(child);
        return { key: deeper.key, error: deeper.error ?? call.error ?? child.error };
      }
      const index = call.attempts.length - 1;
      return {
        key: index > 0 ? attemptKey(call, index) : call.key,
        error: call.attempts[index]?.error ?? call.error,
      };
    }
    return reported ?? { key: run.key, error: run.error };
  };

  const failed = [...thread.runs]
    .reverse()
    .find((run) => !run.parentRunId && run.status === 'FAILED');
  if (!failed) return undefined;
  const found = within(failed);
  const error = failed.error ?? found.error;
  return error ? { key: found.key, error } : undefined;
}

export function runWorkMs(run: ThreadRun): number {
  return run.items.reduce((total, item) => {
    if (item.kind !== 'turn') return total;
    const tools = item.toolCalls.reduce((sum, call) => sum + call.workMs, 0);
    return total + (item.endedAt - item.startedAt) + tools;
  }, 0);
}

function matches(text: string, search: string): boolean {
  return text.toLowerCase().includes(search.toLowerCase());
}

// What a call's row is called: the agent it started, else its tool.
export const callName = (call: ThreadToolCall) =>
  call.agentAddress ? call.agentAddress.split('/').pop() ?? call.name : call.name;

function callMatches(call: ThreadToolCall, filters: Filters): boolean {
  if (filters.tool && callName(call) !== filters.tool) return false;
  if (filters.status && call.status !== filters.status) return false;
  if (
    filters.search &&
    !matches(`${call.name} ${summary(call)} ${JSON.stringify(call.input ?? '')}`, filters.search)
  )
    return false;
  return true;
}

// Keys of the runs, messages, turns and tool calls that pass the filters and are
// in `scope`, or nothing when neither narrows anything. What started another
// agent stays while anything in that agent's runs does, however deep.
export function matchingKeys(
  thread: Thread,
  filters: Filters,
  scope?: Set<string>
): Set<string> | undefined {
  const filtered = Boolean(filters.tool || filters.status || filters.search);
  if (!filtered && !scope) return undefined;
  const inScope = (key: string) => !scope || scope.has(key);
  const keys = new Set<string>();
  const byId = new Map(thread.runs.map((run) => [run.id, run]));
  const done = new Map<string, boolean>();
  // A picked agent's answers are messages, which a tool's name otherwise hides.
  const answering = new Set(
    thread.runs
      .flatMap((run) => turnsOf(run).flatMap((turn) => turn.toolCalls))
      .filter((call) => call.agentAddress && callName(call) === filters.tool)
      .map((call) => call.agentAddress)
  );

  const visit = (run: ThreadRun, filters: Filters): boolean => {
    const visited = `${run.id} ${filters.tool}`;
    const known = done.get(visited);
    if (known !== undefined) return known;
    done.set(visited, false);
    const narrowed = Boolean(filters.tool || filters.status || filters.search);
    let any = !narrowed && inScope(run.key);
    if (any) keys.add(run.key);
    for (const item of run.items) {
      if (item.kind === 'message') {
        if (
          (!filters.tool || answering.has(item.from)) &&
          !filters.status &&
          matches(item.text, filters.search) &&
          inScope(item.key)
        ) {
          keys.add(item.key);
          any = true;
        }
        continue;
      }
      if (
        !filters.tool &&
        inScope(item.key) &&
        (!filters.status || item.status === filters.status) &&
        (!filters.search || matches(`${item.text} ${item.error ?? ''}`, filters.search))
      ) {
        keys.add(item.key);
        any = true;
      }
      for (const call of item.toolCalls) {
        // Picked by the agent's name, all that the agent did is part of the call.
        const picked = call.agentAddress && callName(call) === filters.tool;
        const within = picked ? { ...filters, tool: '' } : filters;
        const inside = call.childRunIds.map((id) => {
          const child = byId.get(id);
          return child ? visit(child, within) : false;
        });
        const own = inScope(call.key) && callMatches(call, filters);
        // Its row names the agent, so the map and timeline count it too.
        if (own) {
          for (const id of call.childRunIds) {
            const child = byId.get(id);
            if (child && inScope(child.key)) keys.add(child.key);
          }
        }
        if (own || inside.some(Boolean)) {
          keys.add(call.key);
          any = true;
        }
      }
    }
    if (any) keys.add(run.key);
    done.set(visited, any);
    return any;
  };
  thread.runs.forEach((run) => visit(run, filters));
  return keys;
}

export type Matching = Set<string> | undefined;

// The turns of a run that pass the filters, each with only its matching calls.
export function visibleTurns(
  run: ThreadRun,
  matching: Matching,
  // Whether a turn that is only there for its calls still says why it made them.
  keepText = false
): ThreadTurn[] {
  if (!matching) return turnsOf(run);
  return turnsOf(run).flatMap((turn) => {
    const toolCalls = turn.toolCalls.filter((call) => matching.has(call.key));
    const self = matching.has(turn.key);
    if (!self && toolCalls.length === 0) return [];
    return [{ ...turn, text: self || keepText ? turn.text : '', toolCalls }];
  });
}

// The messages and turns of a run that the filters leave in, in order.
export function visibleItems(
  run: ThreadRun,
  matching: Matching,
  keepText = false
): Array<ThreadMessage | ThreadTurn> {
  const messages = run.items.filter(
    (item): item is ThreadMessage =>
      item.kind === 'message' && (!matching || matching.has(item.key))
  );
  return [...messages, ...visibleTurns(run, matching, keepText)].sort(
    (a, b) =>
      (a.kind === 'message' ? a.at : a.startedAt) - (b.kind === 'message' ? b.at : b.startedAt)
  );
}

export type Gap<T> = { where: 'before' | 'between' | 'after'; hidden: T[] };

// The list as shown, with a gap wherever something was left out.
export function withGaps<T>(all: T[], isShown: (item: T) => boolean): Array<{ item: T } | Gap<T>> {
  const out: Array<{ item: T } | Gap<T>> = [];
  let hidden: T[] = [];
  const flush = (where: Gap<T>['where']) => {
    if (hidden.length > 0) out.push({ where, hidden });
    hidden = [];
  };
  all.forEach((item) => {
    if (!isShown(item)) return void hidden.push(item);
    flush(out.length === 0 ? 'before' : 'between');
    out.push({ item });
  });
  flush('after');
  return out;
}

// One line of pretty-printed JSON, coloured with the editor theme's tokens.
const jsonToken =
  /("(?:[^"\\]|\\.)*")(\s*:)?|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)|(true|false|null)|([{}[\],])/g;

export function JsonLine({ line }: { line: string }) {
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
export function splitError(error: string): { text: string; json?: unknown } {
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
export function errorSummary(error: string): string {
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

export function ErrorText({ error, className }: { error: string; className?: string }) {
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

// Names this visit to a page, so what the reader had set on it can be put back.
export function historyKey(scope: string): string | undefined {
  if (typeof window === 'undefined') return undefined;
  const state = window.history.state as { __TSR_key?: string; key?: string } | null;
  const entry = state?.__TSR_key ?? state?.key;
  return entry && `${entry}:${scope}`;
}
