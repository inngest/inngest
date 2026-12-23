import {
  measureTimeline,
  timeLabel,
  viewKey,
  type AxisWindow,
  type TimelinePlan,
  type TimelineView,
} from './buildThread';
import { attemptKey, pathTo, shortId, turnsOf } from './threadShared';
import type { Thread, ThreadRun, ThreadToolCall } from './threadTypes';

// What the timeline is zoomed to, as the rest of the page needs it.
export type Scope = {
  id: string;
  label: string;
  // The runs, messages, turns and tool calls it covers. What encloses them is
  // left out: whoever filters by this keeps those anyway.
  keys: Set<string>;
  // The one item it is about; a range has none.
  focus?: string;
  // Where it is on the timeline's axis.
  range: AxisWindow;
  // Rows that have to be open for the focus to be on screen.
  open: Set<string>;
};

export function scopeOf(
  thread: Thread,
  plan: TimelinePlan,
  view: TimelineView,
  now = Date.now()
): Scope | undefined {
  let scope: Omit<Scope, 'id'> | undefined;
  if (view.mode === 'item') {
    scope =
      view.item.type === 'run'
        ? runScope(thread, plan, view.item.id, now)
        : blockScope(thread, plan, view.item.id, now);
  } else {
    const range = rangeShown(view);
    scope = range && rangeScope(thread, plan, range, now);
  }
  return scope && { id: viewKey(view), ...scope };
}

// The stretch a view is about. Once slid away from the dragged range, what is on
// screen is what counts.
export function rangeShown(view: Exclude<TimelineView, { mode: 'item' }>): AxisWindow | undefined {
  const { band } = view;
  if (view.mode === 'all') return band;
  const inside = band && band[0] >= view.window[0] - 1 && band[1] <= view.window[1] + 1;
  return inside ? band : view.window;
}

function blockScope(
  thread: Thread,
  plan: TimelinePlan,
  id: string,
  now: number
): Omit<Scope, 'id'> | undefined {
  const block =
    plan.blocks.find((b) => b.id === id) ??
    // It was waiting to start when picked and has a bar of its own since.
    plan.blocks.find((b) => b.id === id.replace(/:queued$/, ''));
  if (!block) return undefined;
  if (block.kind === 'agent') return runScope(thread, plan, block.runId, now);
  const call = thread.runs
    .filter((run) => run.id === block.runId)
    .flatMap((run) => turnsOf(run).flatMap((turn) => turn.toolCalls))
    .find((c) => c.key === block.key);
  if (!call) return undefined;
  const attempt = Number(block.id.slice(call.key.length + 1));
  const retried = call.attempts.length > 1 && attempt < call.attempts.length;
  const focus = retried ? attemptKey(call, attempt) : call.key;
  return {
    label: retried ? `${call.name}, attempt ${attempt + 1}` : call.name,
    keys: new Set([call.key]),
    focus,
    range: rangeOf(plan, [(retried && call.attempts[attempt]) || call], now),
    open: new Set(pathTo(thread, focus)?.open),
  };
}

function runScope(
  thread: Thread,
  plan: TimelinePlan,
  runId: string,
  now: number
): Omit<Scope, 'id'> | undefined {
  const run = thread.runs.find((r) => r.id === runId);
  if (!run) return undefined;
  const keys = new Set<string>();
  const add = (r: ThreadRun) => {
    if (keys.has(r.key)) return;
    keys.add(r.key);
    for (const item of r.items) {
      keys.add(item.key);
      if (item.kind !== 'turn') continue;
      for (const call of item.toolCalls) {
        keys.add(call.key);
        thread.runs.filter((child) => call.childRunIds.includes(child.id)).forEach(add);
      }
    }
  };
  add(run);
  // A started agent has no row of its own: it is shown under the call that did it.
  const call = startedBy(thread, run);
  if (call) keys.add(call.key);
  const focus = call?.key ?? run.key;
  return {
    label: call ? run.agent : `${run.agent} ${shortId(run.id)}`,
    keys,
    focus,
    range: rangeOf(plan, [run], now),
    open: new Set([...(pathTo(thread, focus)?.open ?? []), focus]),
  };
}

function startedBy(thread: Thread, run: ThreadRun): ThreadToolCall | undefined {
  const parent = thread.runs.find((r) => r.id === run.parentRunId);
  return (
    parent &&
    turnsOf(parent)
      .flatMap((turn) => turn.toolCalls)
      .find((call) => call.childRunIds.includes(run.id))
  );
}

function rangeScope(
  thread: Thread,
  plan: TimelinePlan,
  range: AxisWindow,
  now: number
): Omit<Scope, 'id'> {
  const place = placer(plan, now);
  // Neighbours that only touch the edge of the range are not in it.
  const edge = (range[1] - range[0]) * 0.005;
  const covers = (from: number, to: number) => {
    const [a, b] = [place(from), place(to)];
    return a === b
      ? a >= range[0] - edge && a <= range[1] + edge
      : a < range[1] - edge && b > range[0] + edge;
  };
  const keys = new Set<string>();
  for (const run of thread.runs) {
    const before = keys.size;
    for (const turn of turnsOf(run)) {
      const end = (item: { status: string; endedAt: number }) =>
        item.status === 'RUNNING' ? now : item.endedAt;
      if (covers(turn.startedAt, end(turn))) keys.add(turn.key);
      for (const call of turn.toolCalls) {
        const spans = call.attempts.length > 0 ? call.attempts : [call];
        if (spans.some((span) => covers(span.startedAt, end(span)))) keys.add(call.key);
      }
    }
    // Waits take no width, so a message can share its place with another run's work.
    if (keys.size === before) continue;
    for (const item of run.items) {
      if (item.kind === 'message' && covers(item.at, item.at)) keys.add(item.key);
    }
    const end = run.status === 'RUNNING' ? now : run.endedAt;
    if (covers(end, end)) keys.add(run.key);
  }
  return {
    label: `${timeLabel(range[0])} to ${timeLabel(range[1])}`,
    keys,
    range,
    open: new Set(),
  };
}

type Span = { status?: string; startedAt: number; endedAt: number };

// The stretch of the axis that shows all of `items`, and `within` if given.
export function rangeOf(
  plan: TimelinePlan,
  items: Span[],
  now = Date.now(),
  within?: AxisWindow
): AxisWindow {
  const place = placer(plan, now);
  const starts = items.map((item) => place(item.startedAt));
  const ends = items.map((item) => place(item.status === 'RUNNING' ? now : item.endedAt));
  return [
    Math.min(...starts, within?.[0] ?? Infinity),
    Math.max(...ends, within?.[1] ?? -Infinity),
  ];
}

// Where a moment falls on the timeline's axis, which leaves out the waits.
function placer(plan: TimelinePlan, now: number): (time: number) => number {
  const { times, busy } = plan;
  const { work } = measureTimeline(plan, now);
  return (time) => {
    let low = 0;
    let high = times.length;
    while (low < high) {
      const middle = (low + high) >> 1;
      if ((times[middle] as number) <= time) low = middle + 1;
      else high = middle;
    }
    if (low === 0) return 0;
    const i = low - 1;
    const into = busy[i] ? Math.min(time, now) - (times[i] as number) : 0;
    return Math.min((work[i] as number) + Math.max(into, 0), work[low] as number);
  };
}
