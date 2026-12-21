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
  if (status === 'Failed' || status === 'Cancelled') return 'FAILED';
  if (endedAt === undefined) return 'RUNNING';
  return 'COMPLETED';
}

// An errored attempt is retried, so the step is still going while its run is.
function attemptStatus(status: string, runOpen: boolean): ItemStatus {
  if (status === 'Completed') return 'COMPLETED';
  if (status === 'Failed') return 'FAILED';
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
  const parent = /:([0-9A-Z]{26})\./.exec(row.thread_key);
  const run: ThreadRun = {
    kind: 'run',
    key: `${row.id}:run`,
    id: row.id,
    agent,
    functionSlug: row.function_slug,
    threadKey: row.thread_key,
    nested,
    parentRunId: nested ? parent?.[1] : undefined,
    status,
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
    stepsByRun.set(step.run_id, [...(stepsByRun.get(step.run_id) ?? []), step]);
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
    const address = run.threadKey.split(':')[0];
    const call = toolCalls.find((c) => c.runId === run.parentRunId && c.agentAddress === address);
    call?.childRunIds.push(run.id);
  }

  const last = runs[runs.length - 1];
  return {
    key,
    status: runs.some((run) => run.status === 'RUNNING') ? 'RUNNING' : last?.status ?? 'COMPLETED',
    runs,
    turns: turns.length,
    toolCalls: toolCalls.length,
    runMs: runs.reduce((total, run) => total + (run.endedAt - run.startedAt), 0),
    startedAt: runs[0]?.queuedAt ?? now,
    lastActivityAt: Math.max(0, ...runs.map((run) => run.endedAt)),
  };
}

export type TimelineBlock = {
  id: string;
  // Key of the item the block selects; a retried tool call has one per attempt.
  key: string;
  label: string;
  kind: 'agent' | 'model' | 'tool';
  tone: 'default' | 'retried' | 'failed' | 'running';
  // Row the block sits on: one per agent thread. A thread's block is the line
  // its turns hang on. Tool calls are drawn inside their turn, and those that
  // ran at the same time each take one of `lanes` slices of its height.
  depth: number;
  lane?: number;
  lanes?: number;
  // For a turn, the share of the packed width its model call took: the part
  // of the bar that has no tool calls drawn over it.
  head?: number;
  // Fractions of the packed width.
  left: number;
  width: number;
  durationMs: number;
  // Work in flight that has not been recorded yet.
  live?: boolean;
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
  tone: TimelineBlock['tone'];
  startedAt: number;
  endedAt: number;
  // Number of the turn the piece belongs to.
  turn?: number;
  live?: boolean;
};

function tone(status: ItemStatus): TimelineBlock['tone'] {
  if (status === 'FAILED') return 'failed';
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
function runPieces(run: ThreadRun, now: number): Piece[] {
  const recorded = recordedPieces(run);
  if (run.status !== 'RUNNING') return recorded;
  const from = Math.max(run.startedAt, ...recorded.map((piece) => piece.endedAt));
  return [
    ...recorded,
    {
      key: run.key,
      label: 'Working',
      kind: 'model',
      tone: 'running',
      live: true,
      startedAt: from,
      endedAt: Math.max(now, from + 1),
    },
  ];
}

// Lays a thread out as an icicle: each run is a block, with its model calls
// and tool calls beneath it and the runs of agents it started beneath those.
// Time when nothing was working is squeezed to a sliver, so a thread that
// waited an hour for a reply still reads as its few seconds of work.
export function layoutTimeline(
  thread: Thread,
  now: number = Date.now(),
  gap = 0.01,
  minShare = 0.06
): Timeline {
  const pieces = new Map(thread.runs.map((run) => [run.id, runPieces(run, now)]));
  const all = [...pieces.values()].flat().sort((a, b) => a.startedAt - b.startedAt);
  if (all.length === 0) return { blocks: [], rows: 0, workMs: 0 };

  // Elementary intervals between every piece boundary. Intervals nothing was
  // working in are squeezed to a gap; short ones are widened to a floor so a
  // 1ms tool call still gets room for its name. Order and nesting survive
  // because the mapping stays monotonic.
  const times = [
    ...new Set(all.flatMap((p) => [p.startedAt, Math.max(p.endedAt, p.startedAt + 1)])),
  ].sort((a, b) => a - b);
  const covered = (start: number, end: number) =>
    all.some((p) => p.startedAt < end && Math.max(p.endedAt, p.startedAt + 1) > start);
  const segments: Array<{ start: number; end: number; weight: number; idle: boolean }> = [];
  let workMs = 0;
  for (let i = 0; i < times.length - 1; i++) {
    const start = times[i] as number;
    const end = times[i + 1] as number;
    const idle = !covered(start, end);
    if (!idle) workMs += end - start;
    segments.push({ start, end, weight: end - start, idle });
  }
  const floor = workMs * minShare;
  let weightTotal = 0;
  let idleCount = 0;
  for (const seg of segments) {
    if (seg.idle) {
      idleCount++;
      continue;
    }
    seg.weight = Math.max(seg.weight, floor);
    weightTotal += seg.weight;
  }
  const scale = (1 - gap * idleCount) / weightTotal;
  const position = (t: number) => {
    let x = 0;
    for (const seg of segments) {
      if (t <= seg.start) return x;
      if (seg.idle) {
        x += gap;
        continue;
      }
      if (t <= seg.end) return x + ((t - seg.start) / (seg.end - seg.start)) * seg.weight * scale;
      x += seg.weight * scale;
    }
    return x;
  };

  // One row per agent thread, however many times it was woken: its turns are
  // bars along the row with their tool calls inside them. A thread started by
  // another goes on the first row beneath its starter that is free for the
  // whole time it was alive, so rows are reused wherever threads do not overlap.
  const end = (piece: Piece) => Math.max(piece.endedAt, piece.startedAt + 1);
  const groups = new Map<string, ThreadRun[]>();
  for (const run of thread.runs) {
    if ((pieces.get(run.id) ?? []).length === 0) continue;
    const id = run.nested ? run.threadKey : '';
    groups.set(id, [...(groups.get(id) ?? []), run]);
  }

  const rows: Array<Array<[number, number]>> = [];
  const place = (left: number, right: number, from: number): number => {
    for (let row = from; ; row++) {
      const taken = (rows[row] ??= []);
      if (taken.every(([l, r]) => right <= l + 1e-6 || left >= r - 1e-6)) {
        taken.push([left, right]);
        return row;
      }
    }
  };

  const blocks: TimelineBlock[] = [];
  const rowOf = new Map<string, number>();
  for (const [id, runs] of groups) {
    const all = runs.flatMap((run) => pieces.get(run.id) ?? []);
    const first = runs[0] as ThreadRun;
    const left = position(Math.min(...all.map((p) => p.startedAt)));
    const right = Math.max(position(Math.max(...all.map(end))), left + 0.004);
    const parent = first.parentRunId ? rowOf.get(first.parentRunId) : undefined;
    const row = place(left, right, parent === undefined ? 0 : parent + 1);
    for (const run of runs) rowOf.set(run.id, row);
    blocks.push({
      id: `thread:${id}`,
      key: first.key,
      label: first.agent,
      kind: 'agent',
      tone: runs.some((run) => run.status === 'RUNNING')
        ? 'running'
        : tone((runs[runs.length - 1] as ThreadRun).status),
      depth: row,
      left,
      width: right - left,
      durationMs: all.reduce((total, p) => total + (p.endedAt - p.startedAt), 0),
    });

    for (const run of runs) {
      const own = pieces.get(run.id) ?? [];
      // Tool calls of one turn that overlap are sliced into the bar's height.
      const slices = new Map<number, Array<[number, number]>>();
      const sliceOf = new Map<Piece, number>();
      for (const piece of own) {
        if (piece.kind !== 'tool' || piece.turn === undefined) continue;
        const taken = slices.get(piece.turn) ?? [];
        const l = position(piece.startedAt);
        const r = Math.max(position(end(piece)), l + 0.004);
        const free = taken.findIndex(([, until]) => l >= until - 1e-6);
        const slice = free === -1 ? taken.length : free;
        taken[slice] = [l, r];
        slices.set(piece.turn, taken);
        sliceOf.set(piece, slice);
      }

      const firstTurn = Math.min(...own.flatMap((p) => (p.turn === undefined ? [] : [p.turn])));
      own.forEach((piece, index) => {
        const l = position(piece.startedAt);
        const turn = piece.kind === 'model' && piece.turn !== undefined;
        // A turn runs from its model call to the end of the tools it called.
        const until = turn
          ? Math.max(...own.filter((p) => p.turn === piece.turn).map(end))
          : end(piece);
        const r = Math.max(position(until), l + 0.004);
        const tool = piece.kind === 'tool';
        blocks.push({
          id: piece.live ? `${piece.key}:live` : `${piece.key}:${index}`,
          key: piece.key,
          // The first turn of a run carries the agent's name; the rest count on.
          label: !turn ? piece.label : piece.turn === firstTurn ? run.agent : `${piece.turn}`,
          kind: piece.kind,
          tone: piece.tone,
          depth: row,
          lane: tool ? sliceOf.get(piece) ?? 0 : undefined,
          lanes: tool ? slices.get(piece.turn ?? -1)?.length ?? 1 : undefined,
          head: turn ? Math.max(position(end(piece)) - l, 0.004) : undefined,
          left: l,
          width: r - l,
          durationMs: until - piece.startedAt,
          live: piece.live,
        });
      });
    }
  }

  return { blocks, rows: rows.length, workMs };
}
