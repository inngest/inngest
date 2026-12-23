import { describe, expect, it } from 'vitest';

import {
  axisTicks,
  buildThread,
  crumbsFor,
  cubicBezier,
  fitLabel,
  layoutTimeline,
  measureTimeline,
  panBy,
  placeAt,
  placesOf,
  planTimeline,
  runMoments,
  tickStep,
  timeAt,
  timeLabel,
  zoomTo,
  type Scale,
} from './buildThread';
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

describe('timeline view', () => {
  // Two moments of work; the second is widened to four times its share of time.
  const scale: Scale = {
    offsets: Float64Array.from([0, 0.6, 1]),
    work: Float64Array.from([0, 90_000, 100_000]),
  };

  it('maps between places and work time both ways', () => {
    expect(placeAt(scale, 45_000)).toBeCloseTo(0.3);
    expect(placeAt(scale, 95_000)).toBeCloseTo(0.8);
    expect(timeAt(scale, 0.8)).toBeCloseTo(95_000);
    expect(placeAt(scale, 200_000)).toBe(1);
    expect(timeAt(scale, -1)).toBe(0);
  });

  it('has no window when zoomed out to everything, and never an empty one', () => {
    expect(zoomTo(scale, -0.1, 1.2)).toBeUndefined();
    expect(zoomTo(scale, 0, 0.6)).toEqual([0, 90_000]);
    const [a, b] = zoomTo(scale, 0.3, 0.3) as [number, number];
    expect(b - a).toBeCloseTo(1);
  });

  it('pans by screen distance and stops at the ends', () => {
    const window = zoomTo(scale, 0.2, 0.4) as [number, number];
    expect(placesOf(scale, panBy(scale, window, 0.1))[0]).toBeCloseTo(0.3);
    expect(placesOf(scale, panBy(scale, window, -5))).toEqual([0, expect.closeTo(0.2)]);
    expect(placesOf(scale, panBy(scale, window, 5))).toEqual([expect.closeTo(0.8), 1]);
  });

  it('keeps a window on the same work as live work grows', () => {
    const grown: Scale = {
      offsets: Float64Array.from([0, 0.3, 1]),
      work: Float64Array.from([0, 90_000, 300_000]),
    };
    const window = zoomTo(scale, 0, 0.6) as [number, number];
    expect(placesOf(grown, window)).toEqual([0, 0.3]);
    expect(placesOf(grown, undefined)).toEqual([0, 1]);
  });

  it('chooses tick steps by the length in view', () => {
    expect([3000, 8000, 20_000, 45_000, 77_000, 141_000].map(tickStep)).toEqual([
      500, 1000, 2000, 5000, 15_000, 30_000,
    ]);
    expect(tickStep(1)).toBe(1);
    expect(tickStep(90)).toBe(20);
    expect(tickStep(3_600_000)).toBe(900_000);
  });

  it('labels ticks in work time, clear of the ends and each other', () => {
    const ticks = axisTicks(scale, undefined, 1000, 7);
    expect(ticks[0]).toEqual({ label: '15s', x: 100 });
    for (let i = 1; i < ticks.length; i++) {
      expect((ticks[i]?.x ?? 0) - (ticks[i - 1]?.x ?? 0)).toBeGreaterThan(30);
    }
    expect(ticks.every((tick) => tick.x > 30 && tick.x < 920)).toBe(true);
  });

  it('writes times the way the design does', () => {
    expect([0, 40, 1500, 2000, 61_500, 120_000, 3_900_000].map(timeLabel)).toEqual([
      '0s',
      '40ms',
      '1.5s',
      '2s',
      '1m 1.5s',
      '2m',
      '1h 5m',
    ]);
    expect(timeLabel(9420, 20)).toBe('9.42s');
  });

  it('fits a label to the width in view', () => {
    const block = { name: 'company.lookup', time: '1.5s', agent: true, charWidth: 7 };
    const fit = (visible: number, endVisible = true) => fitLabel({ ...block, visible, endVisible });
    expect(fit(39)).toBeUndefined();
    expect(fit(43)).toBeUndefined();
    expect(fit(72)).toEqual({ text: 'company…', icon: false, time: false });
    expect(fit(140)).toEqual({ text: 'company.lookup', icon: true, time: false });
    expect(fit(200)).toEqual({ text: 'company.lookup', icon: true, time: true });
    expect(fit(200, false)?.time).toBe(false);
  });

  it('eases from start to end', () => {
    const ease = cubicBezier(0.2, 0.8, 0.2, 1);
    expect([ease(0), ease(1)]).toEqual([0, 1]);
    expect(ease(0.5)).toBeGreaterThan(0.9);
    expect(cubicBezier(0, 0, 1, 1)(0.3)).toBeCloseTo(0.3);
  });

  it('trails from the outermost run down through the agents to a block', () => {
    const thread = buildThread(
      'root',
      [
        run(deskRun, 'desk', 0, 1000),
        run('01AAAAAAAAAAAAAAAAAAAAAAB1', 'analyst', 600, 900, {
          thread_key: `app/analyst:${deskRun}.0.tag.app%2Fdesk`,
        }),
        run('01AAAAAAAAAAAAAAAAAAAAAAC1', 'desk', 2000, 2500),
      ],
      [
        step(deskRun, 'agent:model:1', 0, 500, { toolCalls: [startCall] }),
        step('01AAAAAAAAAAAAAAAAAAAAAAB1', 'agent:model:1', 600, 900),
        step('01AAAAAAAAAAAAAAAAAAAAAAC1', 'agent:model:1', 2000, 2500),
      ]
    );
    const plan = planTimeline(thread);
    const nested = plan.blocks.find((b) => b.kind === 'model' && b.runId.endsWith('B1'));
    const trail = crumbsFor(plan, thread.runs, nested?.id ?? '');
    expect(trail?.run.id).toBe(deskRun);
    expect(trail?.parents.map((b) => b.label)).toEqual(['desk', 'analyst']);
    const moments = runMoments(plan, thread.runs, deskRun) as [number, number];
    expect(moments[0]).toBe(0);
    // The cut is where the next run starts, which takes no room after this one ends.
    expect(plan.cuts).toEqual([moments[1] + 1]);
    const { work } = measureTimeline(plan, base + 5000);
    // 500ms and 300ms of turns, and the 1ms a call without a step is given.
    expect(work[plan.cuts[0] as number]).toBe(801);
  });
});
