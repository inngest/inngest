import { StatusDot } from '@inngest/components/Status/StatusDot';
import { getStatusTextClass } from '@inngest/components/Status/statusClasses';
import { cn } from '@inngest/components/utils/classNames';

import { messageText } from './buildThread';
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
    <span className="flex items-center gap-1.5">
      <StatusDot status={status} size="small" />
      <span className={cn('text-sm', getStatusTextClass(status))}>{statusLabel[status]}</span>
    </span>
  );
}

export type Selection = { selected: string | undefined; onSelect: (key: string) => void };

export type Filters = { run: string; status: string; agent: string; tool: string; search: string };
export const noFilters: Filters = { run: '', status: '', agent: '', tool: '', search: '' };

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
export function matchingKeys(thread: Thread, filters: Filters): Set<string> | undefined {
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

export type Matching = Set<string> | undefined;

// The turns of a run that pass the filters, each with only its matching calls.
export function visibleTurns(run: ThreadRun, matching: Matching): ThreadTurn[] {
  if (!matching) return turnsOf(run);
  return turnsOf(run).flatMap((turn) => {
    const toolCalls = turn.toolCalls.filter((call) => matching.has(call.key));
    const self = matching.has(turn.key);
    if (!self && toolCalls.length === 0) return [];
    return [{ ...turn, text: self ? turn.text : '', toolCalls }];
  });
}

// The messages and turns of a run that the filters leave in, in order.
export function visibleItems(
  run: ThreadRun,
  matching: Matching
): Array<ThreadMessage | ThreadTurn> {
  const messages = run.items.filter(
    (item): item is ThreadMessage =>
      item.kind === 'message' && (!matching || matching.has(item.key))
  );
  return [...messages, ...visibleTurns(run, matching)].sort(
    (a, b) =>
      (a.kind === 'message' ? a.at : a.startedAt) - (b.kind === 'message' ? b.at : b.startedAt)
  );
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
