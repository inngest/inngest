import type {
  ItemStatus,
  Thread,
  ThreadAttempt,
  ThreadMessage,
  ThreadRun,
  ThreadRunRow,
  ThreadStepRow,
  ThreadTurn,
} from './threadTypes';

type Json = Record<string, unknown>;

function parse(value: unknown): unknown {
  if (typeof value !== 'string') return value;
  try {
    return JSON.parse(value);
  } catch {
    return value;
  }
}

function isObject(value: unknown): value is Json {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

// Times arrive as ISO strings, or as epoch milliseconds from Cloud Insights,
// which only prints timestamps to the second.
function ms(value: string | number | null | undefined): number | undefined {
  if (!value) return undefined;
  const t = /^\d+$/.test(String(value)) ? Number(value) : Date.parse(String(value));
  return Number.isNaN(t) ? undefined : t;
}

function errorMessage(value: unknown): string | undefined {
  const error = parse(value);
  if (!error) return undefined;
  if (typeof error === 'string') return error;
  if (isObject(error)) {
    const cause = isObject(error.cause) ? error.cause : undefined;
    const message = error.message ?? cause?.message;
    if (typeof message === 'string') return message;
  }
  return JSON.stringify(error);
}

function runStatus(status: string, endedAt: number | undefined): ItemStatus {
  if (status === 'Failed') return 'FAILED';
  if (status === 'Cancelled') return 'CANCELLED';
  if (endedAt === undefined) return 'RUNNING';
  return 'COMPLETED';
}

// An errored attempt is retried, so the step is still going while its run is.
function attemptStatus(status: string, runOpen: boolean): ItemStatus {
  if (status === 'Completed') return 'COMPLETED';
  if (status === 'Failed') return 'FAILED';
  if (status === 'Cancelled') return 'CANCELLED';
  if (status === 'Errored') return runOpen ? 'RUNNING' : 'FAILED';
  return 'RUNNING';
}

// `output` is what an agent this thread started sends back when it finishes.
const textFields = ['text', 'message', 'content', 'prompt', 'input', 'output'];

export function messageText(data: unknown): string {
  if (typeof data === 'string') return data;
  if (!isObject(data)) return JSON.stringify(data);
  for (const field of textFields) {
    const value = data[field];
    if (typeof value === 'string') return value;
    if (isObject(value)) {
      const inner = Object.values(value);
      if (inner.length === 1 && typeof inner[0] === 'string') return inner[0];
      return JSON.stringify(value, null, 2);
    }
  }
  const { '::agents': _internal, ...rest } = data;
  const values = Object.values(rest);
  if (values.length === 1 && typeof values[0] === 'string') return values[0];
  return JSON.stringify(rest, null, 2);
}

const toolStepId = /^agent:(\d+)\.(\d+):(.+)$/;
const modelStepId = /^agent:model:(\d+)$/;
const readStepId = /^thread:read:\d+$/;
// A start sends its message in a step named after the run and its nth start,
// and the key of the thread it opens carries the same pair.
const startStepId = /:sent:([0-9A-Z]{26}\.\d+):/;
export const startedKey = /:(([0-9A-Z]{26})\.\d+)\./;

function buildRun(row: ThreadRunRow, steps: ThreadStepRow[], rootKey: string, now: number) {
  const startedAt = ms(row.started_at) ?? ms(row.queued_at) ?? now;
  const ended = ms(row.ended_at);
  const status = runStatus(row.status, ended);
  const runOpen = status === 'RUNNING';
  const agent = row.function_slug.startsWith(`${row.app_name}-`)
    ? row.function_slug.slice(row.app_name.length + 1)
    : row.function_slug;

  const messages: ThreadMessage[] = [];
  const turns = new Map<number, ThreadTurn>();
  const toolSteps = new Map<string, ThreadStepRow[]>();

  for (const step of steps) {
    const output = parse(step.output);
    const stepStart = ms(step.started_at) ?? startedAt;
    const stepEnd = ms(step.ended_at) ?? now;

    if (readStepId.test(step.id)) {
      const entries = isObject(output) && Array.isArray(output.entries) ? output.entries : [];
      for (const entry of entries) {
        if (!isObject(entry)) continue;
        const data = entry.data;
        const from = isObject(data) && isObject(data.from) ? data.from.address : undefined;
        messages.push({
          kind: 'message',
          key: `${row.id}:message:${String(entry.id)}`,
          runId: row.id,
          at: typeof entry.ts === 'number' ? entry.ts : stepStart,
          from: typeof from === 'string' ? from : String(entry.name ?? 'event'),
          text: messageText(data),
          raw: entry,
        });
      }
      continue;
    }

    const model = modelStepId.exec(step.id);
    if (model) {
      const n = Number(model[1]);
      const existing = turns.get(n);
      const out = isObject(output) ? output : {};
      turns.set(n, {
        kind: 'turn',
        key: `${row.id}:turn:${n}`,
        runId: row.id,
        n,
        status: attemptStatus(step.status, runOpen),
        startedAt: Math.min(existing?.startedAt ?? stepStart, stepStart),
        endedAt: stepEnd,
        text: typeof out.text === 'string' ? out.text : '',
        model: typeof out.model === 'string' ? out.model : undefined,
        usage: isObject(out.usage) ? (out.usage as Record<string, number>) : undefined,
        error: errorMessage(step.error),
        raw: output ?? parse(step.error),
        toolCalls: [],
      });
      continue;
    }

    const tool = toolStepId.exec(step.id);
    if (tool) {
      const callKey = `${tool[1]}.${tool[2]}`;
      toolSteps.set(callKey, [...(toolSteps.get(callKey) ?? []), step]);
    }
  }

  for (const turn of turns.values()) {
    const raw = isObject(turn.raw) && Array.isArray(turn.raw.toolCalls) ? turn.raw.toolCalls : [];
    raw.forEach((call, index) => {
      if (!isObject(call)) return;
      const name = String(call.name ?? 'tool');
      const rows = toolSteps.get(`${turn.n}.${index}`) ?? [];
      const own = rows.filter((step) => step.id === `agent:${turn.n}.${index}:${name}`);
      const timed = own.length > 0 ? own : rows;
      const attempts: ThreadAttempt[] = own.map((step) => ({
        attempt: Number(step.attempt),
        status: attemptStatus(step.status, false),
        startedAt: ms(step.started_at) ?? turn.endedAt,
        endedAt: ms(step.ended_at) ?? now,
        error: errorMessage(step.error),
      }));
      const last = timed[timed.length - 1];
      const input = call.input;
      const address =
        isObject(input) && typeof input.address === 'string' ? input.address : undefined;

      const callStart =
        timed.length > 0
          ? Math.min(...timed.map((s) => ms(s.started_at) ?? turn.endedAt))
          : turn.endedAt;
      // A run that was cancelled or failed cut short whatever it was last asked
      // to do, and no step records that.
      const cutShort =
        timed.length === 0 &&
        (status === 'CANCELLED' || status === 'FAILED') &&
        turn.n === Math.max(...turns.keys());
      const callEnd =
        timed.length > 0
          ? Math.max(...timed.map((s) => ms(s.ended_at) ?? now))
          : runOpen
          ? now
          : cutShort
          ? ended ?? now
          : turn.endedAt;

      turn.toolCalls.push({
        kind: 'tool',
        key: `${row.id}:tool:${turn.n}.${index}`,
        runId: row.id,
        turn: turn.n,
        name,
        // Tools the agent loop answers itself leave no step behind.
        status: last
          ? attemptStatus(last.status, runOpen)
          : runOpen
          ? 'RUNNING'
          : cutShort
          ? status
          : turn.status,
        startedAt: callStart,
        endedAt: callEnd,
        workMs:
          attempts.length > 0
            ? attempts.reduce((total, a) => total + (a.endedAt - a.startedAt), 0)
            : callEnd - callStart,
        input,
        output: own.length > 0 ? parse(own[own.length - 1]?.output) : undefined,
        error: last ? errorMessage(last.error) : undefined,
        attempts,
        agentAddress: name === 'start_agent' ? address : undefined,
        startId: rows.map((step) => startStepId.exec(step.id)?.[1]).find(Boolean),
        childRunIds: [],
      });
    });
  }

  const items = [...messages, ...turns.values()].sort((a, b) => {
    const at = (item: ThreadMessage | ThreadTurn) =>
      item.kind === 'message' ? item.at : item.startedAt;
    return at(a) - at(b);
  });

  // A run belongs to a thread started by another agent when its thread key
  // names its own function. A run woken by such a thread's reply can carry
  // that thread's key too, but it is still a run of the agent that asked.
  const keyAddress = row.thread_key.split(':')[0] ?? '';
  const nested = row.thread_key !== rootKey && keyAddress.replace('/', '-') === row.function_slug;
  const parent = startedKey.exec(row.thread_key);
  const run: ThreadRun = {
    kind: 'run',
    key: `${row.id}:run`,
    id: row.id,
    agent,
    functionSlug: row.function_slug,
    threadKey: row.thread_key,
    nested,
    parentRunId: nested ? parent?.[2] : undefined,
    status,
    queued: status === 'RUNNING' && ms(row.started_at) === undefined,
    queuedAt: ms(row.queued_at) ?? startedAt,
    startedAt,
    endedAt: ended ?? now,
    error: errorMessage(row.error),
    items,
  };
  return run;
}

export function buildThread(
  key: string,
  runRows: ThreadRunRow[],
  stepRows: ThreadStepRow[],
  now: number = Date.now()
): Thread {
  const stepsByRun = new Map<string, ThreadStepRow[]>();
  for (const step of stepRows) {
    const own = stepsByRun.get(step.run_id);
    if (own) own.push(step);
    else stepsByRun.set(step.run_id, [step]);
  }

  const runs = runRows
    .map((row) => buildRun(row, stepsByRun.get(row.id) ?? [], key, now))
    // Runs queued in the same millisecond must not swap rows from read to read.
    .sort((a, b) => a.queuedAt - b.queuedAt || a.id.localeCompare(b.id));

  const turns = runs.flatMap((run) =>
    run.items.filter((item): item is ThreadTurn => item.kind === 'turn')
  );
  const toolCalls = turns.flatMap((turn) => turn.toolCalls);

  // A run woken by a reply carries the key of the thread that replied, which
  // can be several agents down. That key names the run that started the
  // replying thread; following starters upwards reaches the earlier run of
  // this same agent, and the woken run belongs wherever that one does.
  const byId = new Map(runs.map((run) => [run.id, run]));
  const starter = new Map(
    runs.map((run) => [run.id, /:([0-9A-Z]{26})\./.exec(run.threadKey)?.[1]])
  );
  for (const run of runs) {
    if (run.nested || run.threadKey === key) continue;
    let earlier = byId.get(starter.get(run.id) ?? '');
    for (let hops = 0; earlier && hops < 50; hops++) {
      if (earlier.functionSlug === run.functionSlug) {
        run.threadKey = earlier.threadKey;
        run.nested = earlier.nested;
        run.parentRunId = earlier.parentRunId;
        break;
      }
      earlier = byId.get(starter.get(earlier.id) ?? '');
    }
  }

  for (const run of runs) {
    if (!run.parentRunId) continue;
    // An agent can start the same agent twice, so the address alone does not
    // say which call this run came from. It only stands in until the step that
    // names the start has been read.
    const startId = startedKey.exec(run.threadKey)?.[1];
    const address = run.threadKey.split(':')[0];
    const call =
      toolCalls.find((c) => c.startId !== undefined && c.startId === startId) ??
      toolCalls.find(
        (c) => !c.startId && c.runId === run.parentRunId && c.agentAddress === address
      );
    call?.childRunIds.push(run.id);
  }

  // A call that started an agent resolves before that agent is done, and even
  // when it fails: its status is what became of the agent.
  for (const call of toolCalls) {
    if (call.status !== 'COMPLETED' || call.childRunIds.length === 0) continue;
    const children = runs.filter((run) => call.childRunIds.includes(run.id));
    if (children.some((run) => run.status === 'RUNNING')) call.status = 'RUNNING';
    else if (children[children.length - 1]?.status === 'FAILED') call.status = 'FAILED';
  }

  // Turns count on through all of a thread's runs, for each of its agents. Steps
  // and keys keep the number each run gave its own.
  const counted = new Map<string, number>();
  for (const run of [...runs].sort((a, b) => a.startedAt - b.startedAt)) {
    const thread = `${run.threadKey} ${run.functionSlug}`;
    for (const item of run.items) {
      if (item.kind !== 'turn') continue;
      item.n = (counted.get(thread) ?? 0) + 1;
      counted.set(thread, item.n);
      for (const call of item.toolCalls) call.turn = item.n;
    }
  }

  const last = runs[runs.length - 1];
  return {
    key,
    status: runs.some((run) => run.status === 'RUNNING') ? 'RUNNING' : last?.status ?? 'COMPLETED',
    runs,
    turns: turns.length,
    toolCalls: toolCalls.length,
    runMs: runs.reduce((total, run) => total + (run.queued ? 0 : run.endedAt - run.startedAt), 0),
    startedAt: runs[0]?.queuedAt ?? now,
    lastActivityAt: Math.max(0, ...runs.map((run) => run.endedAt)),
  };
}

// A bar on the timeline: an agent's run, or a tool call beneath it. `from` and
// `to` index the plan's `times`; one past the end is the present. Model calls
// have no bar: they are the part of an agent's with no tool under it.
export type PlannedBlock = {
  id: string;
  // Key of the item the block selects; a retried tool call has one per attempt.
  key: string;
  label: string;
  kind: 'agent' | 'tool';
  tone: 'default' | 'retried' | 'failed' | 'cancelled' | 'running';
  depth: number;
  from: number;
  to: number;
  // Waiting to start. Its width stands for nothing and it takes no time.
  starting?: boolean;
  runId: string;
};

export type TimelinePlan = {
  blocks: PlannedBlock[];
  rows: number;
  // Every moment a piece of work started or ended, in order.
  times: number[];
  // Whether anything was working between each of those and the next.
  busy: boolean[];
  // Moments at which each run after the first begins, leaving out started agents.
  cuts: number[];
};

type Piece = {
  id: string;
  key: string;
  label: string;
  kind: 'model' | 'tool';
  tone: PlannedBlock['tone'];
  startedAt: number;
  endedAt: number;
  // Still going: it ends whenever now is.
  live?: boolean;
  // The run is open, but what is left of it is a wait.
  idle?: boolean;
};

function tone(status: ItemStatus): PlannedBlock['tone'] {
  if (status === 'FAILED') return 'failed';
  if (status === 'CANCELLED') return 'cancelled';
  if (status === 'RUNNING') return 'running';
  return 'default';
}

function recordedPieces(run: ThreadRun): Piece[] {
  const turns = run.items.filter((item): item is ThreadTurn => item.kind === 'turn');
  const open = run.status === 'RUNNING';
  // A run that failed or was cancelled before its model was called still happened.
  if (turns.length === 0 && (run.status === 'FAILED' || run.status === 'CANCELLED')) {
    const { key, startedAt, endedAt } = run;
    return [{ id: key, key, label: '', kind: 'model', tone: tone(run.status), startedAt, endedAt }];
  }
  return turns.flatMap((turn, t) => {
    const model: Piece = {
      id: turn.key,
      key: turn.key,
      label: `Turn ${turn.n}`,
      kind: 'model',
      tone: tone(turn.status),
      startedAt: turn.startedAt,
      endedAt: turn.endedAt,
    };
    const tools = turn.toolCalls.flatMap((call): Piece[] => {
      const piece = { key: call.key, label: call.name, kind: 'tool' as const };
      // A call the model has asked for is under way before any step records it.
      // Only the latest turn can have one: some calls never leave a step.
      // A started agent has a bar of its own, so the call that started it has none.
      if (call.childRunIds.length > 0) return [];
      const going = open && call.status === 'RUNNING' && t === turns.length - 1;
      const done = call.attempts.map((attempt, index): Piece => {
        const last = index === call.attempts.length - 1;
        const failed = attempt.status === 'FAILED';
        return {
          ...piece,
          id: `${call.key}:${index}`,
          tone: !failed ? 'default' : last && call.status === 'FAILED' ? 'failed' : 'retried',
          startedAt: attempt.startedAt,
          endedAt: attempt.endedAt,
        };
      });
      if (going) {
        const from = done[done.length - 1]?.endedAt ?? call.startedAt;
        const id = `${call.key}:${done.length}`;
        return [
          ...done,
          { ...piece, id, tone: 'running', startedAt: from, endedAt: Infinity, live: true },
        ];
      }
      if (done.length > 0) return done;
      return [
        {
          ...piece,
          id: `${call.key}:0`,
          // Nothing says it is under way, so it is not drawn as if it were.
          tone: call.status === 'RUNNING' ? 'default' : tone(call.status),
          startedAt: call.startedAt,
          endedAt: call.endedAt,
        },
      ];
    });
    return [model, ...tools];
  });
}

// A step is only recorded once it finishes, so a run that is still going has
// nothing to show for what it is doing now. That time is counted as work from
// the last thing recorded up to the present.
function runPieces(run: ThreadRun): Piece[] {
  const recorded = recordedPieces(run);
  if (run.status !== 'RUNNING' || run.queued) return recorded;
  const from = recorded.reduce(
    (max, piece) => (piece.live ? max : Math.max(max, endOf(piece))),
    run.startedAt
  );
  // A turn that asked for nothing is the answer: the run is only waiting for
  // more to arrive, so that time is not counted as work.
  const last = run.items.filter((item): item is ThreadTurn => item.kind === 'turn').pop();
  const tail: Piece = {
    id: `${run.key}:live`,
    key: run.key,
    label: '',
    kind: 'model',
    tone: 'running',
    live: true,
    idle: last?.status === 'COMPLETED' && askedForNothing(last.raw),
    startedAt: from,
    endedAt: Infinity,
  };
  return [...recorded, tail];
}

const askedForNothing = (raw: unknown) =>
  isObject(raw) && Array.isArray(raw.toolCalls) && raw.toolCalls.length === 0;

const endOf = (piece: Piece) => Math.max(piece.endedAt, piece.startedAt + 1);

// Rows of intervals that do not overlap, each kept in order.
function createLanes() {
  const lanes: Array<Array<[number, number]>> = [];
  // Where in a row an interval starting at `start` belongs.
  const find = (lane: Array<[number, number]>, start: number) => {
    let low = 0;
    let high = lane.length;
    while (low < high) {
      const middle = (low + high) >> 1;
      if ((lane[middle] as [number, number])[0] < start) low = middle + 1;
      else high = middle;
    }
    return low;
  };
  return {
    free(depth: number, start: number, end: number): boolean {
      const lane = lanes[depth] ?? [];
      const at = find(lane, start);
      const before = lane[at - 1];
      const after = lane[at];
      return !((before && before[1] > start) || (after && after[0] < end));
    },
    take(depth: number, start: number, end: number) {
      const lane = (lanes[depth] ??= []);
      lane.splice(find(lane, start), 0, [start, end]);
    },
  };
}

// The rows a run and its tools occupy, and when.
type Footprint = { runId: string; start: number; end: number; top: number; bottom: number };

// How long a run may go with nothing recorded and still be taken to be working.
const quietMs = 60_000;

// When a run was at it: from its start to its end, but for the time after an
// answer, when it only waits for more to arrive.
function stretches(run: ThreadRun, pieces: Piece[]): Array<[number, number]> {
  if (run.queued) return [];
  const recorded = pieces.filter((piece) => !piece.live).sort((a, b) => a.startedAt - b.startedAt);
  const answers = new Set(
    run.items.flatMap((item) =>
      item.kind === 'turn' && item.status === 'COMPLETED' && askedForNothing(item.raw)
        ? [item.key]
        : []
    )
  );
  const out: Array<[number, number]> = [];
  let from: number | undefined = run.startedAt;
  let last = run.startedAt;
  for (const piece of recorded) {
    from ??= piece.startedAt;
    last = Math.max(last, endOf(piece));
    if (piece.kind === 'model' && answers.has(piece.key)) {
      out.push([from, last]);
      from = undefined;
    }
  }
  if (from !== undefined) {
    out.push([from, run.status === 'RUNNING' ? Infinity : Math.max(last, run.endedAt)]);
  }
  return out;
}

// The moments at which work started or stopped. A run counts by one rule whether
// it is live or over: were the pauses between its steps work until a read told of
// the next step and nothing after, the axis would have to run backwards.
function workOf(runs: ThreadRun[], pieces: Map<string, Piece[]>) {
  const changes = new Map<number, { open: number; steps: number }>();
  const change = (time: number, by: { open?: number; steps?: number }) => {
    if (time === Infinity) return;
    const at = changes.get(time) ?? { open: 0, steps: 0 };
    changes.set(time, { open: at.open + (by.open ?? 0), steps: at.steps + (by.steps ?? 0) });
  };
  for (const run of runs) {
    const own = pieces.get(run.id) ?? [];
    change(run.queued ? run.queuedAt : run.startedAt, {});
    for (const [from, to] of stretches(run, own)) {
      change(from, { open: 1 });
      change(to, { open: -1 });
    }
    for (const piece of own) {
      if (piece.live && piece.kind === 'model') continue;
      change(piece.startedAt, { steps: 1 });
      change(piece.live ? Infinity : endOf(piece), { steps: -1 });
    }
  }
  const moments = [...changes.keys()].sort((a, b) => a - b);
  const times: number[] = [];
  const busy: boolean[] = [];
  let open = 0;
  let steps = 0;
  let quietFrom: number | undefined;
  moments.forEach((time, i) => {
    const by = changes.get(time) as { open: number; steps: number };
    open += by.open;
    steps += by.steps;
    const quiet = steps <= 0 && open > 0;
    quietFrom = quiet ? quietFrom ?? time : undefined;
    const limit = quietFrom === undefined ? Infinity : quietFrom + quietMs;
    times.push(time);
    busy.push(steps > 0 || (quiet && time < limit));
    if (time < limit && limit < (moments[i + 1] ?? Infinity)) {
      times.push(limit);
      busy.push(false);
    }
  });
  return { times, busy };
}

// Works out everything about the timeline that only changes when a read brings
// something new: which blocks there are, which row each is on and which moments
// it spans. Each run is a bar with its tool calls directly beneath, and then the
// runs of agents it started. Rows are only added for work that overlaps.
export function planTimeline(thread: Thread): TimelinePlan {
  const pieces = new Map(thread.runs.map((run) => [run.id, runPieces(run)]));
  const { times, busy } = workOf(thread.runs, pieces);
  const index = new Map(times.map((time, i) => [time, i]));
  const at = (time: number) => index.get(time) ?? times.length;

  const lanes = createLanes();
  const footprints: Footprint[] = [];
  const blocks: PlannedBlock[] = [];
  const depths = new Map<string, number>();
  let rows = 0;

  for (const run of thread.runs) {
    const own = pieces.get(run.id) ?? [];
    if (own.length === 0 && !run.queued) continue;
    const start = own.reduce(
      (min, p) => Math.min(min, p.startedAt),
      run.queued ? run.queuedAt : run.startedAt
    );
    const live = run.queued || own.some((piece) => piece.live);
    const end = Math.max(start + 1, stretches(run, own).pop()?.[1] ?? 0);
    const until = live ? Infinity : end;
    const tools = own.filter((piece) => piece.kind === 'tool');

    // Another agent's rows are kept clear, so that nothing reads as its child.
    const ancestors = new Set(runChain(thread.runs, run.id).map((r) => r.id));
    const near = footprints.filter(
      (f) => !ancestors.has(f.runId) && f.start < until && f.end > start
    );
    const free = (depth: number, from: number, to: number) =>
      lanes.free(depth, from, to) && !near.some((f) => depth >= f.top && depth <= f.bottom);

    const parent = run.parentRunId ? depths.get(run.parentRunId) : undefined;
    let depth = parent === undefined ? 0 : parent + 1;
    const first = tools.reduce((min, p) => Math.min(min, p.startedAt), Infinity);
    const last = tools.reduce((max, p) => Math.max(max, p.live ? Infinity : endOf(p)), 0);
    while (!free(depth, start, until) || (tools.length > 0 && !free(depth + 1, first, last))) {
      depth++;
    }
    lanes.take(depth, start, until);
    depths.set(run.id, depth);

    blocks.push({
      // Its own element, so that the run's bar takes its place rather than moving.
      id: run.queued ? `${run.key}:queued` : run.key,
      key: run.key,
      runId: run.id,
      label: run.queued ? `${run.agent} (starting)` : run.agent,
      kind: 'agent',
      tone: run.queued ? 'running' : tone(run.status),
      depth,
      from: at(start),
      to: run.queued ? at(start) : live ? times.length : at(end),
      starting: run.queued || undefined,
    });

    let bottom = depth;
    for (const piece of tools) {
      const to = piece.live ? Infinity : endOf(piece);
      let row = depth + 1;
      while (!free(row, piece.startedAt, to)) row++;
      lanes.take(row, piece.startedAt, to);
      bottom = Math.max(bottom, row);
      blocks.push({
        id: piece.id,
        key: piece.key,
        runId: run.id,
        label: piece.label,
        kind: 'tool',
        tone: piece.tone,
        depth: row,
        from: at(piece.startedAt),
        to: piece.live ? times.length : at(to),
      });
    }
    footprints.push({ runId: run.id, start, end: until, top: depth, bottom });
    rows = Math.max(rows, bottom + 1);
  }

  const roots = rootRuns(thread.runs);
  const starts = new Map<string, number>();
  for (const block of blocks) {
    const root = roots.get(block.runId) ?? block.runId;
    starts.set(root, Math.min(starts.get(root) ?? times.length, block.from));
  }
  const cuts = [...new Set([...starts.values()].sort((a, b) => a - b).slice(1))].filter(
    (moment) => moment > 0 && moment < times.length
  );

  return { blocks, rows, times, busy, cuts };
}

// The outermost run of each run.
function rootRuns(runs: ThreadRun[]): Map<string, string> {
  return new Map(runs.map((run) => [run.id, runChain(runs, run.id)[0]?.id ?? run.id]));
}

// A run and the runs that started it, outermost first.
export function runChain(runs: ThreadRun[], runId: string): ThreadRun[] {
  const chain: ThreadRun[] = [];
  let run = runs.find((r) => r.id === runId);
  while (run && !chain.includes(run)) {
    chain.unshift(run);
    const parent: string | undefined = run.parentRunId;
    run = parent ? runs.find((r) => r.id === parent) : undefined;
  }
  return chain;
}

// How much work had been done by each moment of a plan, as the thread stood at
// `now`. The axis only advances while something was working: a wait of any
// length takes no room. This is all that moves as live work grows, so it is
// kept to a single pass over the moments.
export function measureTimeline({ times, busy }: TimelinePlan, now: number) {
  const count = times.length;
  const work = new Float64Array(count + 1);
  let total = 0;
  for (let i = 0; i < count; i++) {
    const end = i === count - 1 ? now : Math.min(times[i + 1] as number, now);
    if (busy[i]) total += Math.max(end - (times[i] as number), 0);
    work[i + 1] = total;
  }
  return { work, total };
}

// The view model of the timeline. A place on the axis is a share of all the
// work so far; a time is milliseconds of work since the thread began. The window
// is kept as times, so it stays on the same work while live work grows.
export type AxisWindow = readonly [number, number];

const minWindowMs = 1;

// The window covering two places, or undefined when that is the whole thread.
export function zoomTo(total: number, from: number, to: number): AxisWindow | undefined {
  let a = Math.max(from, 0) * total;
  let b = Math.min(to, 1) * total;
  if (b - a < minWindowMs) {
    a = Math.max(0, (a + b) / 2 - minWindowMs / 2);
    b = Math.min(total, a + minWindowMs);
  }
  if (b <= a || (a <= 0.001 && b >= total - 0.001)) return undefined;
  return [a, b];
}

// The places a window covers now. No window is the whole thread.
export function placesOf(total: number, window: AxisWindow | undefined): [number, number] {
  if (!window || total <= 0) return [0, 1];
  const width = Math.min((window[1] - window[0]) / total, 1);
  const start = Math.min(window[0] / total, 1 - width);
  return width > 0 ? [start, start + width] : [0, 1];
}

// Slides a window along by a share of the whole width, keeping its width.
export function panBy(total: number, window: AxisWindow, delta: number): AxisWindow {
  const [a, b] = placesOf(total, window);
  const start = Math.min(Math.max(a + delta, 0), 1 - (b - a));
  return [start * total, (start + b - a) * total];
}

// `step` is how close together neighbouring labels are, for enough decimals to
// tell them apart.
export function timeLabel(ms: number, step = 100): string {
  if (ms <= 0) return '0s';
  if (ms < 1000) return `${Math.max(Math.round(ms), 1)}ms`;
  const places = step >= 100 ? 1 : step >= 10 ? 2 : 3;
  const round = (value: number) => Math.round(value * 10 ** places) / 10 ** places;
  const s = round(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  const rest = round(s - m * 60);
  if (m >= 60) return `${Math.floor(m / 60)}h${m % 60 ? ` ${m % 60}m` : ''}`;
  return rest ? `${m}m ${rest}s` : `${m}m`;
}

const longSteps = [60, 120, 300, 600, 900, 1800, 3600, 7200, 14400, 43200, 86400].map(
  (s) => s * 1000
);

// How far apart ticks are for a window of this length.
export function tickStep(spanMs: number): number {
  if (spanMs >= 240_000) {
    return (
      longSteps.find((step) => spanMs / step <= 5) ?? Math.ceil(spanMs / 5 / 86400e3) * 86400e3
    );
  }
  if (spanMs >= 120_000) return 30_000;
  if (spanMs >= 60_000) return 15_000;
  if (spanMs >= 30_000) return 5000;
  if (spanMs >= 12_000) return 2000;
  if (spanMs >= 5000) return 1000;
  const magnitude = 10 ** Math.floor(Math.log10(Math.max(spanMs, 1) / 6));
  const step = [1, 2, 5, 10].find((n) => n * magnitude >= spanMs / 6) ?? 10;
  return Math.max(step * magnitude, 1);
}

export type Tick = { label: string; x: number };

// The labelled gridlines between the two ends of the axis, which are always
// labelled. Ticks that would run into an end or each other are left out.
export function axisTicks(
  total: number,
  window: AxisWindow | undefined,
  width: number,
  charWidth: number
): Tick[] {
  const [a, b] = placesOf(total, window);
  const from = a * total;
  const to = b * total;
  const step = tickStep(to - from);
  const min = timeLabel(from, step).length * charWidth + 24;
  const max = width - timeLabel(to, step).length * charWidth - 70;
  const ticks: Tick[] = [];
  let clear = min;
  for (let time = Math.ceil(from / step + 1e-9) * step; time < to; time += step) {
    const x = ((time - from) / (to - from)) * width;
    if (x < clear || x > max) continue;
    const label = timeLabel(time, step);
    ticks.push({ label, x });
    clear = x + label.length * charWidth + 12;
  }
  return ticks;
}

export type BlockLabel = { text: string; icon: boolean; time: boolean };

// What fits in the visible part of a block: nothing, or its name (cut short if
// need be), then its icon, then how long it took.
export function fitLabel({
  visible,
  name,
  time,
  agent,
  endVisible,
  charWidth,
}: {
  visible: number;
  name: string;
  time: string;
  agent: boolean;
  // The duration sits at the block's end, so it needs that end on screen.
  endVisible: boolean;
  charWidth: number;
}): BlockLabel | undefined {
  if (visible < 40) return undefined;
  const showTime = !!time && visible >= 150 && endVisible;
  const icon = agent && visible >= 110;
  const room = visible - 16 - (icon ? 18 : 0) - (showTime ? time.length * charWidth + 10 : 0);
  const chars = Math.floor(room / charWidth);
  if (chars >= name.length) return { text: name, icon, time: showTime };
  if (chars < 4) return undefined;
  return { text: `${name.slice(0, chars - 1)}…`, icon, time: showTime };
}

// The easing of a CSS cubic-bezier from (0,0) to (1,1).
export function cubicBezier(x1: number, y1: number, x2: number, y2: number) {
  const at = (a: number, b: number, t: number) =>
    3 * a * t * (1 - t) ** 2 + 3 * b * t ** 2 * (1 - t) + t ** 3;
  return (x: number) => {
    if (x <= 0) return 0;
    if (x >= 1) return 1;
    let low = 0;
    let high = 1;
    for (let i = 0; i < 24; i++) {
      const middle = (low + high) / 2;
      if (at(x1, x2, middle) < x) low = middle;
      else high = middle;
    }
    return at(y1, y2, (low + high) / 2);
  };
}

export type CrumbTrail = {
  // The outermost run the block belongs to.
  run: ThreadRun;
  // The agents it sits under, outermost first.
  parents: PlannedBlock[];
  block: PlannedBlock;
};

export function crumbsFor(
  plan: TimelinePlan,
  runs: ThreadRun[],
  id: string
): CrumbTrail | undefined {
  const block = plan.blocks.find((b) => b.id === id);
  if (!block) return undefined;
  const chain = runChain(runs, block.runId);
  const run = chain[0];
  if (!run) return undefined;
  const parents = chain.flatMap(
    (r) => plan.blocks.find((b) => b.kind === 'agent' && b.runId === r.id && b.id !== id) ?? []
  );
  return { run, parents, block };
}

// The bars of a run and of everything it started.
export function runBlocks(plan: TimelinePlan, runs: ThreadRun[], runId: string): string[] {
  const roots = rootRuns(runs);
  return plan.blocks.filter((b) => roots.get(b.runId) === runId).map((b) => b.id);
}

// The timeline is drawn as the thread stood a moment ago. By then a read has
// told what happened, so every bar starts, grows at one rate and stops where it
// should, and nothing has to catch up when a read lands.
export type Playhead = { at: number; delay: number; rate?: number };

export const startDelayMs = 2000;
const minDelayMs = 1500;
const maxDelayMs = 15_000;

// A run's last writes can reach a read this much after they happened.
export const ingestMs = 500;
// How long before the horizon the playhead starts to slow.
const easeInMs = 500;

// The delay that covers how old what is known gets before the next read lands.
export function playheadDelay(lateness: number[]): number {
  if (lateness.length === 0) return startDelayMs;
  return Math.min(maxDelayMs, Math.max(minDelayMs, Math.max(...lateness) + 300));
}

// Moves the playhead on by one frame. It closes in on its delay by running up to
// a tenth fast or slow, which cannot be seen, unless it is hopelessly behind.
// Held back by slow reads, it makes up the time at up to twice the pace instead.
// It never passes `horizon`, past which a bar might have to be taken back: it
// slows as it nears it, picks up again gently, and never goes backwards.
export function advancePlayhead(
  { at, delay, rate: was }: Playhead,
  now: number,
  dt: number,
  target: number,
  horizon = Infinity
): Playhead {
  const nextDelay = delay + Math.max(-100 * dt, Math.min(100 * dt, target - delay));
  // How far it would be from its place if it ran this frame at the clock's pace.
  const error = now - nextDelay - at - dt * 1000;
  const live = horizon !== Infinity;
  if (!live && Math.abs(error) > 10_000) return { at: now - nextDelay, delay: nextDelay };
  const most = live ? Math.max(0.1, Math.min(1, (error - 4000) / 6000)) : 0.1;
  const wanted = 1 + Math.max(-0.1, Math.min(most, error / 4000));
  const eased = was === undefined ? wanted : was + Math.max(-dt, Math.min(dt, wanted - was));
  const rate = Math.min(eased, Math.max(horizon - at, 0) / easeInMs);
  return { at: at + dt * 1000 * rate, delay: nextDelay, rate };
}

// A bar as it is about to be drawn, in places on the axis.
export type Spot<T> = { item: T; row: number; place: number; end: number };

// Bars of a row are eased each on its own, so that one can run into the next.
// Given in order of row and time, each ends by the time the next one starts.
export function keepApart<T>(spots: Spot<T>[]): Array<Spot<T> & { next: number }> {
  const kept = spots.map((spot) => ({ ...spot, next: Infinity }));
  for (let i = 1; i < kept.length; i++) {
    const before = kept[i - 1] as (typeof kept)[number];
    const spot = kept[i] as (typeof kept)[number];
    if (spot.row !== before.row) continue;
    spot.place = Math.max(spot.place, before.place);
    spot.end = Math.max(spot.end, spot.place);
    before.end = Math.min(before.end, spot.place);
    before.next = spot.place;
  }
  return kept;
}

// A correction still to be eased out: how many milliseconds of work a bar is
// drawn from where the latest read says it belongs, and how fast that closes.
export type Correction = { x: number; v: number };

const spring = 3.5;

// Closes a correction. While the thread is live, `growth` is how much of the
// clock's pace it is growing at: it closes at no more than 150ms a second (longer
// ones take ten seconds) and takes back no more than a quarter of the growth, so
// speed barely changes and the axis never runs backwards. Once the thread is over
// there is nothing to disturb, and it closes in a few seconds.
export function easeCorrection({ x, v }: Correction, dt: number, growth?: number): Correction {
  if (x === 0) return { x: 0, v: 0 };
  if (growth === undefined) {
    // A critically damped spring: it sets off gently, so the end is not a lurch.
    const speed = v + (-spring * spring * x - 2 * spring * v) * dt;
    const next = x + speed * dt;
    if (Math.abs(next) < 1 || Math.sign(next) !== Math.sign(x)) return { x: 0, v: 0 };
    return { x: next, v: speed };
  }
  let cap = Math.max(150, Math.abs(x) / 10);
  if (x > 0) cap = Math.min(cap, 250 * Math.max(growth, 0));
  const target = -Math.sign(x) * Math.min(cap, Math.abs(x) * 1.2);
  const limit = Math.max(200, cap * 2) * dt;
  let speed = v + Math.max(-limit, Math.min(limit, target - v));
  // The moment growth stops, so does taking back.
  if (x > 0) speed = Math.max(speed, -cap);
  const next = x + speed * dt;
  if (Math.abs(next) < 1 || Math.sign(next) !== Math.sign(x)) return { x: 0, v: 0 };
  return { x: next, v: speed };
}

// What the timeline is showing: everything, one item for as long as it lasts
// (found by id, so it is followed as it grows or moves), or a fixed stretch of
// work. `band` is a dragged selection, drawn over whichever it is.
export type TimelineItem = { type: 'block' | 'run'; id: string };
export type TimelineView =
  | { mode: 'all'; band?: AxisWindow }
  | { mode: 'item'; item: TimelineItem }
  // `item` is what was picked before sliding away: still named, no longer followed.
  // `of` is the `viewKey` of the zoom it was slid from.
  | { mode: 'range'; window: AxisWindow; band?: AxisWindow; item?: TimelineItem; of?: string };

// The stretch of work a view shows now; none is the whole thread. `span` says
// where an item currently starts and ends.
export function windowOf(
  view: TimelineView,
  total: number,
  span: (item: TimelineItem) => AxisWindow | undefined
): AxisWindow | undefined {
  if (view.mode === 'all') return undefined;
  if (view.mode === 'range') return view.window;
  const found = span(view.item);
  return found && zoomTo(total, found[0] / (total || 1), found[1] / (total || 1));
}

// Sliding the window by hand lets go of an item: what is left is a fixed range.
export function panView(
  view: TimelineView,
  total: number,
  window: AxisWindow | undefined,
  delta: number
): TimelineView {
  if (!window) return view;
  const next = panBy(total, window, delta);
  if (Math.abs(next[0] - window[0]) < 1e-3 && Math.abs(next[1] - window[1]) < 1e-3) return view;
  const band = view.mode === 'range' ? view.band : undefined;
  const item = view.mode === 'all' ? undefined : view.item;
  return { mode: 'range', window: next, band, item, of: viewKey(view) };
}

// Which zoom this is. Sliding it along does not make it another one.
export function viewKey(view: TimelineView): string {
  if (view.mode === 'item') return `${view.item.type}:${view.item.id}`;
  if (view.mode === 'range' && view.of) return view.of;
  return `range:${view.band?.join(':') ?? ''}`;
}

const sameSpan = (a?: AxisWindow, b?: AxisWindow) =>
  a === b || (!!a && !!b && Math.abs(a[0] - b[0]) < 1e-3 && Math.abs(a[1] - b[1]) < 1e-3);

const sameItem = (a?: TimelineItem, b?: TimelineItem) => a?.type === b?.type && a?.id === b?.id;

export function sameView(a: TimelineView, b: TimelineView): boolean {
  if (a.mode === 'item') return b.mode === 'item' && sameItem(a.item, b.item);
  if (b.mode === 'item' || a.mode !== b.mode || !sameSpan(a.band, b.band)) return false;
  if (a.mode !== 'range') return true;
  const other = b as typeof a;
  return sameSpan(a.window, other.window) && sameItem(a.item, other.item);
}

// Views gone through, for Back and Forward. An entry keeps the mode, so going
// back to a running item follows it again.
export type ViewHistory = { entries: TimelineView[]; at: number };

export const newHistory = (): ViewHistory => ({ entries: [{ mode: 'all' }], at: 0 });

export function visit({ entries, at }: ViewHistory, view: TimelineView): ViewHistory {
  if (sameView(entries[at] as TimelineView, view)) return { entries, at };
  return { entries: [...entries.slice(0, at + 1), view], at: at + 1 };
}

// Panning is one visit however far it goes: leaving an item or the whole thread
// adds an entry, and further panning changes that one.
export function visitPan(history: ViewHistory, view: TimelineView): ViewHistory {
  const current = history.entries[history.at];
  if (current?.mode !== 'range') return visit(history, view);
  const entries = [...history.entries];
  entries[history.at] = view;
  return { entries, at: history.at };
}
