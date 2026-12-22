import { describe, expect, it } from 'vitest';

import { buildThread, layoutTimeline, measureTimeline, planTimeline } from './buildThread';
import type { ThreadRunRow, ThreadStepRow } from './threadTypes';

const base = Date.parse('2026-12-22T10:00:00Z');
const at = (ms: number) => new Date(base + ms).toISOString();
const deskRun = '01AAAAAAAAAAAAAAAAAAAAAAA0';

function run(id: string, agent: string, from: number, to: number, more = {}): ThreadRunRow {
  return {
    id,
    function_slug: `app-${agent}`,
    app_name: 'app',
    status: 'Completed',
    queued_at: at(from),
    started_at: at(from),
    ended_at: at(to),
    thread_key: 'root',
    error: null,
    ...more,
  };
}

function step(runId: string, id: string, from: number, to: number, output: unknown = {}) {
  return {
    run_id: runId,
    id,
    name: id,
    type: 'run',
    attempt: 0,
    status: 'Completed',
    started_at: at(from),
    ended_at: at(to),
    output: JSON.stringify(output),
    error: null,
  } satisfies ThreadStepRow;
}

const startCall = { name: 'start_agent', input: { address: 'app/analyst' } };

function twoStarts(withStartSteps: boolean) {
  const runs = [
    run(deskRun, 'desk', 0, 1000),
    // Listed out of order: the second start's run was queued first.
    run('01AAAAAAAAAAAAAAAAAAAAAAB2', 'analyst', 1100, 2000, {
      thread_key: `app/analyst:${deskRun}.1.tag.app%2Fdesk`,
    }),
    run('01AAAAAAAAAAAAAAAAAAAAAAB1', 'analyst', 1200, 2000, {
      thread_key: `app/analyst:${deskRun}.0.tag.app%2Fdesk`,
    }),
  ];
  const steps = [step(deskRun, 'agent:model:1', 0, 500, { toolCalls: [startCall, startCall] })];
  if (withStartSteps) {
    steps.push(
      step(deskRun, `agent:1.0:start_agent:sent:${deskRun}.0:send`, 500, 510),
      step(deskRun, `agent:1.1:start_agent:sent:${deskRun}.1:send`, 510, 520)
    );
  }
  return buildThread('root', runs, steps, base + 5000);
}

describe('buildThread', () => {
  it('attaches each run to the call that started it when an agent is started twice', () => {
    const thread = twoStarts(true);
    const turn = thread.runs[0]?.items[0];
    if (turn?.kind !== 'turn') throw new Error('expected a turn');
    expect(turn.toolCalls.map((call) => call.childRunIds)).toEqual([
      ['01AAAAAAAAAAAAAAAAAAAAAAB1'],
      ['01AAAAAAAAAAAAAAAAAAAAAAB2'],
    ]);
  });

  it('falls back to the agent address until the start has been read', () => {
    const turn = twoStarts(false).runs[0]?.items[0];
    if (turn?.kind !== 'turn') throw new Error('expected a turn');
    expect(turn.toolCalls.flatMap((call) => call.childRunIds)).toHaveLength(2);
  });

  it('shows a cancelled last run as cancelled, not failed', () => {
    const thread = buildThread('root', [run(deskRun, 'desk', 0, 10, { status: 'Cancelled' })], []);
    expect(thread.status).toBe('CANCELLED');
  });

  it('is running while any run is open', () => {
    const thread = buildThread(
      'root',
      [run(deskRun, 'desk', 0, 10, { status: 'Running', ended_at: null })],
      []
    );
    expect(thread.status).toBe('RUNNING');
  });
});

describe('layoutTimeline', () => {
  const turns = (count: number, gapMs: number) =>
    buildThread(
      'root',
      [run(deskRun, 'desk', 0, count * (100 + gapMs))],
      Array.from({ length: count }, (_, i) =>
        step(deskRun, `agent:model:${i + 1}`, i * (100 + gapMs), i * (100 + gapMs) + 100)
      )
    );

  it('gives waits no room at all', () => {
    const { blocks, workMs } = layoutTimeline(turns(2, 3_600_000));
    const [first, second] = blocks.filter((block) => block.kind === 'model');
    expect(workMs).toBe(200);
    expect(first).toMatchObject({ left: 0, width: 0.5 });
    expect(second).toMatchObject({ left: 0.5, width: 0.5 });
  });

  it('keeps every block on the axis and in order however many waits there are', () => {
    const { blocks } = layoutTimeline(turns(500, 60_000));
    const models = blocks.filter((block) => block.kind === 'model');
    expect(models).toHaveLength(500);
    models.forEach((block, i) => {
      expect(block.width).toBeGreaterThan(0);
      expect(block.left).toBeGreaterThanOrEqual(models[i - 1]?.left ?? 0);
      expect(block.left + block.width).toBeLessThanOrEqual(1.01);
    });
  });

  it('is empty for a thread with no steps', () => {
    const thread = buildThread('root', [run(deskRun, 'desk', 0, 10)], []);
    expect(layoutTimeline(thread)).toEqual({ blocks: [], rows: 0, workMs: 0 });
  });

  it('grows a running thread with the clock, on the same rows', () => {
    const thread = buildThread(
      'root',
      [run(deskRun, 'desk', 0, 0, { status: 'Running', ended_at: null })],
      [step(deskRun, 'agent:model:1', 0, 1000)]
    );
    const early = layoutTimeline(thread, base + 2000);
    const later = layoutTimeline(thread, base + 5000);
    expect(early.workMs).toBe(2000);
    expect(later.workMs).toBe(5000);
    const tail = (t: typeof early) => t.blocks.find((block) => block.label === 'Working');
    expect(tail(early)).toMatchObject({ left: 0.5, width: 0.5 });
    expect(tail(later)).toMatchObject({ left: 0.2, width: 0.8, depth: tail(early)?.depth });
  });

  it('shows a run that has not started as starting, without counting its wait', () => {
    const waiting = { status: 'Queued', started_at: null, ended_at: null };
    const thread = buildThread(
      'root',
      [run(deskRun, 'desk', 0, 1000), run('01B', 'desk', 1000, 0, waiting)],
      [step(deskRun, 'agent:model:1', 0, 1000)],
      base + 61_000
    );
    const { blocks, workMs } = layoutTimeline(thread, base + 61_000);
    expect(workMs).toBe(1000);
    expect(thread.runMs).toBe(1000);
    const starting = blocks.filter((block) => block.starting);
    expect(starting.map((block) => block.label)).toEqual(['desk', 'Starting...']);
    for (const block of starting) {
      expect(block.durationMs).toBe(0);
      expect(block.left + block.width).toBeCloseTo(1);
    }
  });

  it('keeps blocks that share a row from overlapping', () => {
    const { blocks } = layoutTimeline(turns(50, 10));
    const rows = new Map<number, Array<[number, number]>>();
    for (const { depth, left, width } of blocks)
      rows.set(depth, [...(rows.get(depth) ?? []), [left, left + width]]);
    for (const row of rows.values()) {
      row.sort((a, b) => a[0] - b[0]);
      row.forEach(([left], i) => {
        if (i > 0) expect(left).toBeGreaterThanOrEqual((row[i - 1]?.[1] ?? 0) - 0.005);
      });
    }
  });

  it('measures a very long thread quickly enough to do on every frame', () => {
    const plan = planTimeline(turns(10_000, 10));
    const started = performance.now();
    for (let i = 0; i < 100; i++) measureTimeline(plan, base + 200_000_000 + i);
    // About 0.1ms each; the limit only catches a return to quadratic work.
    expect((performance.now() - started) / 100).toBeLessThan(8);
  });
});
