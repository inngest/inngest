import { buildThread, startedKey } from './buildThread';
import type { Thread, ThreadRunRow, ThreadStepRow } from './threadTypes';

// Insights returns at most this many rows, whatever LIMIT a query asks for.
export const pageSize = 1000;
// Steps past this are not loaded, and the thread says so.
const maxSteps = 10_000;
// Steps can reach Insights out of order, so a read looks back this far behind
// the newest one it has seen, and a finished run is read for as long again.
const overlapMs = 30_000;
// A run that ended this long ago has no steps still on their way.
const longEndedMs = 300_000;

// Where a page of steps, in the order (ended_at, run_id, id, attempt), starts.
export type StepsAfter = { endedAt: number; runId?: string; id?: string; attempt?: number };

type Queries = {
  runs: () => Promise<ThreadRunRow[]>;
  // Steps of the given runs that ended after `after`, or have not ended yet.
  steps: (runIds: string[], after: StepsAfter | undefined) => Promise<ThreadStepRow[]>;
  parent?: () => string | undefined;
};

const time = (value: string | number | null): number =>
  value === null || value === ''
    ? NaN
    : /^\d+$/.test(String(value))
    ? Number(value)
    : Date.parse(String(value));

// The runs of a thread out of those of the whole conversation it is part of. A
// thread another agent started shares that conversation's session, so opening it
// by its own key keeps its runs and those of the threads it went on to start.
export function runsOfThread(key: string, root: string | undefined, rows: ThreadRunRow[]) {
  if (root === undefined || root === key) return rows;
  // The agent that asked is woken by the reply under this key too, but that run
  // is not part of this thread.
  const slug = key.split(':')[0]?.replace('/', '-');
  const own = rows.filter((row) => row.thread_key === key && row.function_slug === slug);
  const kept = new Set(own.map((row) => row.id));
  for (let size = -1; size !== kept.size; ) {
    size = kept.size;
    for (const row of rows) {
      const starter = startedKey.exec(row.thread_key)?.[2];
      if (starter && kept.has(starter)) kept.add(row.id);
    }
  }
  return rows.filter((row) => kept.has(row.id));
}

// The thread that started this one: that of the run its key names. A run woken
// by a reply carries the replier's key, so its own thread is that of the run of
// the same agent that started the replier. Failing that, the conversation's
// session, unless that is a thread some agent started: a follow-up run can
// carry its own key there.
export function parentThread(key: string, root: string | undefined, rows: ThreadRunRow[]) {
  const starterOf = (threadKey: string) => startedKey.exec(threadKey)?.[2];
  const byId = new Map(rows.map((row) => [row.id, row]));
  const starter = starterOf(key);
  if (!starter) return undefined;
  let run = byId.get(starter);
  for (let hops = 0; run && hops < 50; hops++) {
    const threadKey = run.thread_key;
    const own = threadKey.split(':')[0]?.replace('/', '-') === run.function_slug;
    if (!starterOf(threadKey) || own) return threadKey === key ? undefined : threadKey;
    let earlier = byId.get(starterOf(threadKey) ?? '');
    while (earlier && earlier.function_slug !== run.function_slug && hops++ < 50) {
      earlier = byId.get(starterOf(earlier.thread_key) ?? '');
    }
    run = earlier;
  }
  return root && root !== key && !starterOf(root) ? root : undefined;
}

// Reads one thread again and again, fetching each step once. A finished run
// never changes, so once its last steps have had time to arrive it is read in
// full a final time and then left alone; an idle thread costs one small query.
export function createThreadReader(key: string, queries: Queries) {
  const steps = new Map<string, ThreadStepRow>();
  const settled = new Set<string>();
  const endSeenAt = new Map<string, number>();
  let newest: number | undefined;
  let known = new Set<string>();
  let lastRuns = '';
  let last: Thread | null = null;

  async function readSteps(runIds: string[], from: StepsAfter | undefined): Promise<boolean> {
    let changed = false;
    let after = from;
    while (runIds.length > 0 && steps.size < maxSteps) {
      const page = await queries.steps(runIds, after);
      for (const row of page) {
        const id = `${row.run_id}:${row.id}:${row.attempt}`;
        const had = steps.get(id);
        if (!had || had.status !== row.status || had.ended_at !== row.ended_at) changed = true;
        steps.set(id, row);
      }
      const end = [...page].reverse().find((row) => !Number.isNaN(time(row.ended_at)));
      if (page.length < pageSize || !end) break;
      after = {
        endedAt: time(end.ended_at),
        runId: end.run_id,
        id: end.id,
        attempt: Number(end.attempt),
      };
    }
    return changed;
  }

  return async function read(now: number = Date.now()): Promise<Thread | null> {
    const runs = await queries.runs();
    if (runs.length === 0) return null;

    const open: string[] = [];
    const settling: string[] = [];
    for (const run of runs) {
      if (settled.has(run.id)) continue;
      const ended = time(run.ended_at);
      if (Number.isNaN(ended)) {
        open.push(run.id);
        continue;
      }
      const seen = endSeenAt.get(run.id) ?? now;
      endSeenAt.set(run.id, seen);
      if (now - ended > longEndedMs || now - seen >= overlapMs) settling.push(run.id);
      else open.push(run.id);
    }

    // A run seen for the first time has nothing read yet, however old its
    // steps are, so the cursor does not apply to it.
    const fresh = open.filter((id) => !known.has(id));
    const followed = open.filter((id) => known.has(id));
    const changed = [
      await readSteps([...settling, ...fresh], undefined),
      await readSteps(followed, newest === undefined ? undefined : { endedAt: newest - overlapMs }),
    ].some(Boolean);

    // Nothing moves on until every page has arrived, so a failed read is
    // simply repeated.
    settling.forEach((id) => settled.add(id));
    known = new Set(runs.map((run) => run.id));
    for (const row of steps.values()) {
      const ended = time(row.ended_at);
      if (!Number.isNaN(ended) && (newest === undefined || ended > newest)) newest = ended;
    }

    const runsNow = JSON.stringify(runs);
    if (last && last.status !== 'RUNNING' && !changed && runsNow === lastRuns) return last;
    lastRuns = runsNow;
    const ordered = [...steps.values()].sort(
      (a, b) =>
        (time(a.started_at) || 0) - (time(b.started_at) || 0) ||
        Number(a.attempt) - Number(b.attempt)
    );
    last = {
      ...buildThread(key, runs, ordered, now),
      readAt: now,
      parent: queries.parent?.(),
      truncated: runs.length >= pageSize || steps.size >= maxSteps,
    };
    return last;
  };
}

// The SQL condition for steps after a point. Times are compared as epoch
// milliseconds, which both Insights return alike.
export function stepsAfterSql(after: StepsAfter | undefined, quote: (v: string) => string) {
  if (!after) return '';
  const ended = 'toUnixTimestamp64Milli(ended_at)';
  const past =
    after.runId === undefined || after.id === undefined
      ? `${ended} >= ${after.endedAt}`
      : `(${ended}, run_id, id, attempt) > (${after.endedAt}, ${quote(after.runId)}, ${quote(
          after.id
        )}, ${after.attempt ?? 0})`;
  return ` AND (ended_at IS NULL OR ${past})`;
}
