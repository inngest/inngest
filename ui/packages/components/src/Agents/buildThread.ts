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
const startedKey = /:(([0-9A-Z]{26})\.\d+)\./;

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
  tone: 'default' | 'retried' | 'failed' | 'cancelled' | 'running';
  depth: number;
  // Fractions of the packed width.
  left: number;
  width: number;
  durationMs: number;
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
};

function tone(status: ItemStatus): TimelineBlock['tone'] {
  if (status === 'FAILED') return 'failed';
  if (status === 'CANCELLED') return 'cancelled';
  if (status === 'RUNNING') return 'running';
  return 'default';
}

function runPieces(run: ThreadRun): Piece[] {
  return run.items.flatMap((item) => {
    if (item.kind !== 'turn') return [];
    const model: Piece = {
      key: item.key,
      label: `Turn ${item.n}`,
      kind: 'model',
      tone: tone(item.status),
      startedAt: item.startedAt,
      endedAt: item.endedAt,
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
        };
      });
    });
    return [model, ...tools];
  });
}

const endOf = (piece: Piece) => Math.max(piece.endedAt, piece.startedAt + 1);

// Maps wall-clock time onto the axis, which only advances while something was
// working: a wait of any length takes no room. Short stretches of work are
// widened to a floor so a 1ms tool call still gets space for its name. Order
// and nesting survive because the mapping stays monotonic.
function workAxis(pieces: Piece[], minShare: number) {
  const changes = new Map<number, number>();
  for (const piece of pieces) {
    changes.set(piece.startedAt, (changes.get(piece.startedAt) ?? 0) + 1);
    changes.set(endOf(piece), (changes.get(endOf(piece)) ?? 0) - 1);
  }
  const times = [...changes.keys()].sort((a, b) => a - b);
  const spans: number[] = [];
  let open = 0;
  let workMs = 0;
  for (let i = 0; i < times.length - 1; i++) {
    open += changes.get(times[i] as number) as number;
    const span = open > 0 ? (times[i + 1] as number) - (times[i] as number) : 0;
    spans.push(span);
    workMs += span;
  }

  const floor = workMs * minShare;
  const offsets = [0];
  for (const span of spans) {
    offsets.push((offsets[offsets.length - 1] as number) + (span > 0 ? Math.max(span, floor) : 0));
  }
  const total = offsets[offsets.length - 1] as number;
  const index = new Map(times.map((time, i) => [time, i]));
  // Only ever asked about the start or end of a piece.
  const position = (time: number) => (offsets[index.get(time) ?? 0] as number) / total;
  return { position, workMs };
}

// Lays a thread out as an icicle: each run is a block, with its model calls
// and tool calls beneath it and the runs of agents it started beneath those.
export function layoutTimeline(thread: Thread, minShare = 0.06): Timeline {
  const pieces = new Map(thread.runs.map((run) => [run.id, runPieces(run)]));
  const all = [...pieces.values()].flat();
  if (all.length === 0) return { blocks: [], rows: 0, workMs: 0 };
  const { position, workMs } = workAxis(all, minShare);

  const lanes: Array<Array<[number, number]>> = [];
  const place = (left: number, right: number, from: number): number => {
    for (let depth = from; ; depth++) {
      const lane = (lanes[depth] ??= []);
      if (lane.every(([l, r]) => right <= l + 1e-6 || left >= r - 1e-6)) {
        lane.push([left, right]);
        return depth;
      }
    }
  };

  const blocks: TimelineBlock[] = [];
  const depths = new Map<string, number>();
  for (const run of thread.runs) {
    const own = pieces.get(run.id) ?? [];
    if (own.length === 0) continue;
    const left = position(own.reduce((min, p) => Math.min(min, p.startedAt), Infinity));
    const right = Math.max(
      position(own.reduce((max, p) => Math.max(max, endOf(p)), 0)),
      left + 0.004
    );
    const parent = run.parentRunId ? depths.get(run.parentRunId) : undefined;
    const depth = place(left, right, parent === undefined ? 0 : parent + 1);
    depths.set(run.id, depth);
    blocks.push({
      id: run.key,
      key: run.key,
      label: run.agent,
      kind: 'agent',
      tone: tone(run.status),
      depth,
      left,
      width: right - left,
      durationMs: own.reduce((total, p) => total + (p.endedAt - p.startedAt), 0),
    });
    own.forEach((piece, index) => {
      const l = position(piece.startedAt);
      const r = Math.max(position(endOf(piece)), l + 0.004);
      blocks.push({
        id: `${piece.key}:${index}`,
        key: piece.key,
        label: piece.label,
        kind: piece.kind,
        tone: piece.tone,
        depth: place(l, r, depth + 1),
        left: l,
        width: r - l,
        durationMs: piece.endedAt - piece.startedAt,
      });
    });
  }

  return { blocks, rows: lanes.length, workMs };
}
