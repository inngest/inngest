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
      const callEnd =
        timed.length > 0
          ? Math.max(...timed.map((s) => ms(s.ended_at) ?? now))
          : runOpen
          ? now
          : turn.endedAt;

      turn.toolCalls.push({
        kind: 'tool',
        key: `${row.id}:tool:${turn.n}.${index}`,
        runId: row.id,
        turn: turn.n,
        name,
        // Tools the agent loop answers itself leave no step behind.
        status: last ? attemptStatus(last.status, runOpen) : runOpen ? 'RUNNING' : turn.status,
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
    .sort((a, b) => a.queuedAt - b.queuedAt);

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

// A block of the timeline before it has a place on the axis. `from` and `to`
// index the plan's `times`; one past the end is the present.
export type PlannedBlock = {
  id: string;
  // Key of the item the block selects; a retried tool call has one per attempt.
  key: string;
  label: string;
  kind: 'agent' | 'model' | 'tool';
  tone: 'default' | 'retried' | 'failed' | 'cancelled' | 'running';
  depth: number;
  from: number;
  to: number;
  // Time worked, without the part of live work that is still growing.
  durationMs: number;
  // When the live work in the block began.
  live?: number;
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

export type TimelineBlock = PlannedBlock & {
  // Fractions of the packed width.
  left: number;
  width: number;
};

export type Timeline = {
  blocks: TimelineBlock[];
  rows: number;
  // Time spent working, which is what the axis measures.
  workMs: number;
};

type Piece = {
  key: string;
  label: string;
  kind: 'model' | 'tool';
  tone: PlannedBlock['tone'];
  startedAt: number;
  endedAt: number;
  // Number of the turn the piece belongs to.
  turn?: number;
  // Still going: it ends whenever now is.
  live?: boolean;
};

function tone(status: ItemStatus): PlannedBlock['tone'] {
  if (status === 'FAILED') return 'failed';
  if (status === 'CANCELLED') return 'cancelled';
  if (status === 'RUNNING') return 'running';
  return 'default';
}

function recordedPieces(run: ThreadRun): Piece[] {
  return run.items.flatMap((item) => {
    if (item.kind !== 'turn') return [];
    const model: Piece = {
      key: item.key,
      label: `Turn ${item.n}`,
      kind: 'model',
      tone: tone(item.status),
      startedAt: item.startedAt,
      endedAt: item.endedAt,
      turn: item.n,
    };
    const tools = item.toolCalls.flatMap((call): Piece[] => {
      if (call.attempts.length === 0) {
        return [
          {
            key: call.key,
            label: call.name,
            kind: 'tool',
            tone: tone(call.status),
            startedAt: call.startedAt,
            endedAt: call.endedAt,
            turn: item.n,
          },
        ];
      }
      return call.attempts.map((attempt, index) => {
        const last = index === call.attempts.length - 1;
        const failed = attempt.status === 'FAILED';
        return {
          key: call.key,
          label: call.name,
          kind: 'tool',
          tone: !failed ? 'default' : last && call.status === 'FAILED' ? 'failed' : 'retried',
          startedAt: attempt.startedAt,
          endedAt: attempt.endedAt,
          turn: item.n,
        };
      });
    });
    return [model, ...tools];
  });
}

// A step is only recorded once it finishes, so a run that is still going has
// nothing to show for what it is doing now. That work is drawn as a tail from
// the last thing recorded up to the present.
function runPieces(run: ThreadRun): Piece[] {
  const recorded = recordedPieces(run);
  if (run.status !== 'RUNNING' || run.queued) return recorded;
  const from = recorded.reduce((max, piece) => Math.max(max, endOf(piece)), run.startedAt);
  return [
    ...recorded,
    {
      key: run.key,
      label: 'Working',
      kind: 'model',
      tone: 'running',
      live: true,
      startedAt: from,
      endedAt: Infinity,
    },
  ];
}

const endOf = (piece: Piece) => Math.max(piece.endedAt, piece.startedAt + 1);

// Rows of intervals that do not overlap, each kept in order.
function createLanes() {
  const lanes: Array<Array<[number, number]>> = [];
  return {
    count: () => lanes.length,
    // The first row at or below `from` with room.
    place(start: number, end: number, from: number): number {
      for (let depth = from; ; depth++) {
        const lane = (lanes[depth] ??= []);
        let low = 0;
        let high = lane.length;
        while (low < high) {
          const middle = (low + high) >> 1;
          if ((lane[middle] as [number, number])[0] < start) low = middle + 1;
          else high = middle;
        }
        const before = lane[low - 1];
        const after = lane[low];
        if ((before && before[1] > start) || (after && after[0] < end)) continue;
        lane.splice(low, 0, [start, end]);
        return depth;
      }
    },
  };
}

// Works out everything about the timeline that only changes when a read brings
// something new: which blocks there are, which row each is on and which moments
// it spans. Each run is a block, with its turns beneath it, their tool calls
// beneath those, and then the runs of agents it started.
export function planTimeline(thread: Thread): TimelinePlan {
  const pieces = new Map(thread.runs.map((run) => [run.id, runPieces(run)]));
  const changes = new Map<number, number>();
  const change = (time: number, by: number) => changes.set(time, (changes.get(time) ?? 0) + by);
  for (const own of pieces.values()) {
    for (const piece of own) {
      change(piece.startedAt, 1);
      if (!piece.live) change(endOf(piece), -1);
    }
  }
  const times = [...changes.keys()].sort((a, b) => a - b);
  let open = 0;
  const busy = times.map((time) => (open += changes.get(time) as number) > 0);
  const index = new Map(times.map((time, i) => [time, i]));
  const at = (time: number) => index.get(time) ?? times.length;

  const lanes = createLanes();
  const blocks: PlannedBlock[] = [];
  const depths = new Map<string, number>();
  for (const run of thread.runs) {
    const own = pieces.get(run.id) ?? [];
    if (own.length === 0 && !run.queued) continue;
    const parent = run.parentRunId ? depths.get(run.parentRunId) : undefined;
    const top = parent === undefined ? 0 : parent + 3;

    if (run.queued) {
      let from = times.findIndex((time) => time > run.queuedAt);
      if (from === -1) from = times.length;
      const depth = lanes.place(run.queuedAt, Infinity, top);
      depths.set(run.id, depth);
      const block = {
        key: run.key,
        runId: run.id,
        tone: 'running',
        from,
        to: from,
        durationMs: 0,
      } as const;
      blocks.push(
        { ...block, id: run.key, label: run.agent, kind: 'agent', depth, starting: true },
        {
          ...block,
          id: `${run.key}:live`,
          label: 'Starting...',
          kind: 'model',
          depth: lanes.place(run.queuedAt, Infinity, depth + 1),
          starting: true,
        }
      );
      continue;
    }

    const start = own.reduce((min, piece) => Math.min(min, piece.startedAt), Infinity);
    const end = own.reduce((max, piece) => Math.max(max, endOf(piece)), 0);
    const live = own.find((piece) => piece.live)?.startedAt;
    const depth = lanes.place(start, end, top);
    depths.set(run.id, depth);
    blocks.push({
      id: run.key,
      key: run.key,
      runId: run.id,
      label: run.agent,
      kind: 'agent',
      tone: tone(run.status),
      depth,
      from: at(start),
      to: at(end),
      durationMs: own.reduce(
        (total, piece) => total + (piece.live ? 0 : piece.endedAt - piece.startedAt),
        0
      ),
      live,
    });

    // A tool call belongs to the turn that made it, so a turn's bar runs from
    // its model call to the end of its tools, and they sit on the rows beneath.
    const turnEnds = new Map<number, number>();
    for (const piece of own) {
      if (piece.turn === undefined) continue;
      turnEnds.set(piece.turn, Math.max(turnEnds.get(piece.turn) ?? 0, endOf(piece)));
    }
    own.forEach((piece, i) => {
      const tool = piece.kind === 'tool';
      const until =
        tool || piece.turn === undefined ? endOf(piece) : turnEnds.get(piece.turn) ?? endOf(piece);
      blocks.push({
        id: piece.live ? `${piece.key}:live` : `${piece.key}:${i}`,
        key: piece.key,
        runId: run.id,
        label: piece.label,
        kind: piece.kind,
        tone: piece.tone,
        depth: lanes.place(piece.startedAt, until, depth + (tool ? 2 : 1)),
        from: at(piece.startedAt),
        to: at(until),
        durationMs: piece.live ? 0 : until - piece.startedAt,
        live: piece.live ? piece.startedAt : undefined,
      });
    });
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

  return { blocks, rows: lanes.count(), times, busy, cuts };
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

// Stretches of work narrower than this share are widened to it, so a 1ms tool
// call still gets space for its name.
const minShare = 0.06;
const minWidth = 0.004;
const startingWidth = 0.12;

// Where each moment of a plan falls on the axis at `now`, as fractions of its
// width. The axis only advances while something was working: a wait of any
// length takes no room. This is all that moves as live work grows, so it is
// kept to a single pass over the moments.
export function measureTimeline({ times, busy }: TimelinePlan, now: number) {
  const count = times.length;
  const offsets = new Float64Array(count + 1);
  // Time actually worked up to each moment, before anything is widened.
  const work = new Float64Array(count + 1);
  let workMs = 0;
  const span = (i: number) => {
    if (!busy[i]) return 0;
    const start = times[i] as number;
    return i === count - 1 ? Math.max(now - start, 1) : (times[i + 1] as number) - start;
  };
  for (let i = 0; i < count; i++) {
    workMs += span(i);
    work[i + 1] = workMs;
  }
  const floor = workMs * minShare;
  let total = 0;
  for (let i = 0; i < count; i++) {
    const ms = span(i);
    total += ms > 0 ? Math.max(ms, floor) : 0;
    offsets[i + 1] = total;
  }
  if (total > 0) for (let i = 1; i <= count; i++) offsets[i] = (offsets[i] as number) / total;
  return { offsets, work, workMs };
}

export function blockPosition(block: PlannedBlock, offsets: Float64Array): [number, number] {
  const left = offsets[block.from] ?? 0;
  if (block.starting) return [Math.min(left, 1 - startingWidth), startingWidth];
  return [left, Math.max((offsets[block.to] ?? 0) - left, minWidth)];
}

export function layoutTimeline(thread: Thread, now: number = Date.now()): Timeline {
  const plan = planTimeline(thread);
  const { offsets, workMs } = measureTimeline(plan, now);
  const blocks = plan.blocks.map((block) => {
    const [left, width] = blockPosition(block, offsets);
    return { ...block, left, width };
  });
  return { blocks, rows: plan.rows, workMs };
}

// The view model of the timeline. A place on the axis is a fraction of the whole
// thread's width; a time is milliseconds of work since the thread began. The
// window is kept as times, so it stays on the same work while live work grows.
export type Scale = { offsets: Float64Array; work: Float64Array };
export type AxisWindow = readonly [number, number];

function interpolate(from: Float64Array, to: Float64Array, value: number): number {
  let low = 0;
  let high = from.length - 1;
  if (value <= (from[0] as number)) return to[0] as number;
  if (value >= (from[high] as number)) return to[high] as number;
  while (high - low > 1) {
    const middle = (low + high) >> 1;
    if ((from[middle] as number) <= value) low = middle;
    else high = middle;
  }
  const a = from[low] as number;
  const share = (value - a) / ((from[high] as number) - a || 1);
  return (to[low] as number) + share * ((to[high] as number) - (to[low] as number));
}

export const placeAt = (scale: Scale, time: number) => interpolate(scale.work, scale.offsets, time);
export const timeAt = (scale: Scale, place: number) =>
  interpolate(scale.offsets, scale.work, place);

const minWindowMs = 1;

// The window covering two places, or undefined when that is the whole thread.
export function zoomTo(scale: Scale, from: number, to: number): AxisWindow | undefined {
  const total = scale.work[scale.work.length - 1] ?? 0;
  let a = timeAt(scale, Math.max(from, 0));
  let b = timeAt(scale, Math.min(to, 1));
  if (b - a < minWindowMs) {
    a = Math.max(0, (a + b) / 2 - minWindowMs / 2);
    b = Math.min(total, a + minWindowMs);
  }
  if (b <= a || (a <= 0.001 && b >= total - 0.001)) return undefined;
  return [a, b];
}

// The places a window covers now. No window is the whole thread.
export function placesOf(scale: Scale, window: AxisWindow | undefined): [number, number] {
  if (!window) return [0, 1];
  const a = placeAt(scale, window[0]);
  const b = placeAt(scale, window[1]);
  return b > a ? [a, b] : [0, 1];
}

// Slides a window along by a share of the whole width, keeping its width.
export function panBy(scale: Scale, window: AxisWindow, delta: number): AxisWindow {
  const [a, b] = placesOf(scale, window);
  const start = Math.min(Math.max(a + delta, 0), 1 - (b - a));
  return [timeAt(scale, start), timeAt(scale, start + (b - a))];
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
  scale: Scale,
  window: AxisWindow | undefined,
  width: number,
  charWidth: number
): Tick[] {
  const [a, b] = placesOf(scale, window);
  const from = timeAt(scale, a);
  const to = timeAt(scale, b);
  const step = tickStep(to - from);
  const min = timeLabel(from, step).length * charWidth + 24;
  const max = width - timeLabel(to, step).length * charWidth - 70;
  const ticks: Tick[] = [];
  let clear = min;
  for (let time = Math.ceil(from / step + 1e-9) * step; time < to; time += step) {
    const x = Math.round(((placeAt(scale, time) - a) / (b - a)) * width);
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

// The moments spanned by a run and everything it started.
export function runMoments(
  plan: TimelinePlan,
  runs: ThreadRun[],
  runId: string
): [number, number] | undefined {
  const roots = rootRuns(runs);
  const own = plan.blocks.filter((b) => roots.get(b.runId) === runId);
  if (own.length === 0) return undefined;
  return [
    own.reduce((min, b) => Math.min(min, b.from), Infinity),
    own.reduce((max, b) => Math.max(max, b.to), 0),
  ];
}
