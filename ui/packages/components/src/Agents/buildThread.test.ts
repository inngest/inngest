import { describe, expect, it } from 'vitest';

import {
  advancePlayhead,
  axisTicks,
  buildThread,
  crumbsFor,
  cubicBezier,
  easeCorrection,
  fitLabel,
  keepApart,
  measureTimeline,
  newHistory,
  panBy,
  panView,
  placesOf,
  planTimeline,
  playheadDelay,
  runBlocks,
  sameView,
  tickStep,
  timeLabel,
  visit,
  visitPan,
  windowOf,
  zoomTo,
  type TimelineView,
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

  it('ends a call the run was cancelled in the middle of when the run did', () => {
    const thread = buildThread(
      'root',
      [run(deskRun, 'desk', 0, 9000, { status: 'Cancelled' })],
      [step(deskRun, 'agent:model:1', 0, 1000, { toolCalls: [{ name: 'fetch' }] })]
    );
    const turn = thread.runs[0]?.items[0];
    if (turn?.kind !== 'turn') throw new Error('expected a turn');
    expect(turn.toolCalls[0]).toMatchObject({
      status: 'CANCELLED',
      startedAt: base + 1000,
      endedAt: base + 9000,
    });
  });

  it('gives the call that started an agent the status of that agent', () => {
    const after = (more: object) => {
      const thread = buildThread(
        'root',
        [
          run(deskRun, 'desk', 0, 1000),
          run('01AAAAAAAAAAAAAAAAAAAAAAB1', 'analyst', 600, 900, {
            thread_key: `app/analyst:${deskRun}.0.tag.app%2Fdesk`,
            ...more,
          }),
        ],
        [step(deskRun, 'agent:model:1', 0, 500, { toolCalls: [startCall] })]
      );
      const turn = thread.runs[0]?.items[0];
      return turn?.kind === 'turn' ? turn.toolCalls[0]?.status : undefined;
    };
    expect(after({ status: 'Running', ended_at: null })).toBe('RUNNING');
    expect(after({ status: 'Failed' })).toBe('FAILED');
    expect(after({})).toBe('COMPLETED');
  });

  it('counts turns on through a thread, and apart for each agent it starts', () => {
    const helper = '01AAAAAAAAAAAAAAAAAAAAAAB1';
    const later = '01AAAAAAAAAAAAAAAAAAAAAAC1';
    const thread = buildThread(
      'root',
      [
        run(deskRun, 'desk', 0, 1000),
        run(helper, 'analyst', 600, 900, { thread_key: `app/analyst:${deskRun}.0.x.app%2Fdesk` }),
        run(later, 'desk', 2000, 3000),
      ],
      [
        step(deskRun, 'agent:model:1', 0, 500, { toolCalls: [startCall] }),
        step(deskRun, 'agent:model:2', 900, 1000),
        step(helper, 'agent:model:1', 600, 900),
        step(later, 'agent:model:1', 2000, 2500, { toolCalls: [{ name: 'search' }] }),
        step(later, 'agent:1.0:search', 2500, 2600),
      ]
    );
    const turns = thread.runs.map((r) => r.items.flatMap((i) => (i.kind === 'turn' ? [i] : [])));
    expect(turns.map((own) => own.map((t) => t.n))).toEqual([[1, 2], [1], [3]]);
    const last = turns[2]?.[0];
    // The key and the step it was read from keep the run's own number.
    expect(last?.key).toBe(`${later}:turn:1`);
    expect(last?.toolCalls[0]).toMatchObject({ turn: 3, key: `${later}:tool:1.0` });
    expect(last?.toolCalls[0]?.attempts).toHaveLength(1);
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

describe('planTimeline', () => {
  const turns = (count: number, gapMs: number) =>
    buildThread(
      'root',
      [run(deskRun, 'desk', 0, count * (100 + gapMs))],
      Array.from({ length: count }, (_, i) =>
        step(deskRun, `agent:model:${i + 1}`, i * (100 + gapMs), i * (100 + gapMs) + 100)
      )
    );

  it('gives waits no room at all', () => {
    const plan = planTimeline(turns(2, 3_600_000));
    expect(measureTimeline(plan, base + 8_000_000).total).toBe(200);
  });

  it('keeps runs queued together in one order, however they are read', () => {
    const rows = [run(deskRun, 'desk', 0, 10), run('01AAAAAAAAAAAAAAAAAAAAAAB1', 'desk', 0, 10)];
    const ids = (order: typeof rows) => buildThread('root', order, []).runs.map((r) => r.id);
    expect(ids([...rows].reverse())).toEqual(ids(rows));
  });

  it('counts no work after a live run has given its answer', () => {
    const live = (output: unknown) =>
      planTimeline(
        buildThread(
          'root',
          [run(deskRun, 'desk', 0, 0, { status: 'Running', ended_at: null })],
          [step(deskRun, 'agent:model:1', 0, 100, output)],
          base + 5000
        )
      );
    expect(measureTimeline(live({ toolCalls: [] }), base + 5000).total).toBe(100);
    expect(measureTimeline(live({ toolCalls: [{ name: 'a' }] }), base + 5000).total).toBe(5000);
  });

  it('is empty for a thread with no steps', () => {
    const plan = planTimeline(buildThread('root', [run(deskRun, 'desk', 0, 10)], []));
    expect(plan).toMatchObject({ blocks: [], rows: 0 });
  });

  it('draws no bar for a model call, and tools directly under their agent', () => {
    const thread = buildThread(
      'root',
      [run(deskRun, 'desk', 0, 1000)],
      [
        step(deskRun, 'agent:model:1', 0, 500, { toolCalls: [{ name: 'search' }] }),
        step(deskRun, 'agent:1.0:search', 500, 900),
      ]
    );
    const { blocks, rows } = planTimeline(thread);
    expect(blocks.map((b) => [b.label, b.depth])).toEqual([
      ['desk', 0],
      ['search', 1],
    ]);
    expect(rows).toBe(2);
  });

  it('puts a started agent under its parent, and adds rows only for overlaps', () => {
    const child = (id: string, n: number, from: number, to: number) => [
      run(id, 'analyst', from, to, { thread_key: `app/analyst:${deskRun}.${n}.tag.app%2Fdesk` }),
    ];
    const depths = (second: number) => {
      const thread = buildThread(
        'root',
        [
          run(deskRun, 'desk', 0, 1000),
          ...child('01AAAAAAAAAAAAAAAAAAAAAAB1', 0, 100, 400),
          ...child('01AAAAAAAAAAAAAAAAAAAAAAB2', 1, second, second + 300),
        ],
        [
          step(deskRun, 'agent:model:1', 0, 1000),
          step('01AAAAAAAAAAAAAAAAAAAAAAB1', 'agent:model:1', 100, 400),
          step('01AAAAAAAAAAAAAAAAAAAAAAB2', 'agent:model:1', second, second + 300),
        ]
      );
      return planTimeline(thread).blocks.map((b) => b.depth);
    };
    expect(depths(500)).toEqual([0, 1, 1]);
    expect(depths(200)).toEqual([0, 1, 2]);
  });

  it('counts a running thread up to the moment asked for, whatever is known after', () => {
    const open = { status: 'Running', ended_at: null };
    const plan = planTimeline(
      buildThread(
        'root',
        [run(deskRun, 'desk', 0, 0, open)],
        [step(deskRun, 'agent:model:1', 0, 1000)]
      )
    );
    expect(measureTimeline(plan, base + 500).total).toBe(500);
    expect(measureTimeline(plan, base + 5000).total).toBe(5000);
    expect(plan.blocks).toMatchObject([{ label: 'desk', to: plan.times.length }]);
  });

  it('grows a tool the model has asked for before its step is recorded', () => {
    const thread = buildThread(
      'root',
      [run(deskRun, 'desk', 0, 0, { status: 'Running', ended_at: null })],
      [step(deskRun, 'agent:model:1', 0, 1000, { toolCalls: [{ name: 'draft' }] })],
      base + 1200
    );
    const plan = planTimeline(thread);
    const tool = plan.blocks.find((b) => b.kind === 'tool');
    expect(tool).toMatchObject({ label: 'draft', tone: 'running', to: plan.times.length });
    const { work } = measureTimeline(plan, base + 9000);
    expect((work[tool?.to ?? 0] ?? 0) - (work[tool?.from ?? 0] ?? 0)).toBe(8000);
  });

  it('shows a run that has not started as starting, without counting its wait', () => {
    const waiting = { status: 'Queued', started_at: null, ended_at: null };
    const thread = buildThread(
      'root',
      [run(deskRun, 'desk', 0, 1000), run('01B', 'desk', 1000, 0, waiting)],
      [step(deskRun, 'agent:model:1', 0, 1000)],
      base + 61_000
    );
    const plan = planTimeline(thread);
    expect(measureTimeline(plan, base + 61_000).total).toBe(1000);
    expect(thread.runMs).toBe(1000);
    expect(plan.blocks.filter((b) => b.starting).map((b) => b.label)).toEqual(['desk (starting)']);
  });

  it('keeps blocks that share a row from overlapping', () => {
    const { blocks } = planTimeline(turns(50, 10));
    const rows = new Map<number, Array<[number, number]>>();
    for (const { depth, from, to } of blocks)
      rows.set(depth, [...(rows.get(depth) ?? []), [from, to]]);
    for (const row of rows.values()) {
      row.sort((a, b) => a[0] - b[0]);
      row.forEach(([from], i) => {
        if (i > 0) expect(from).toBeGreaterThanOrEqual(row[i - 1]?.[1] ?? 0);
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

describe('live work under a started agent', () => {
  const child = '01AAAAAAAAAAAAAAAAAAAAAAB1';
  const live = { status: 'Running', ended_at: null };
  const runs = (more = {}) => [
    run(deskRun, 'desk', 0, 0, live),
    run(child, 'analyst', 500, 0, {
      thread_key: `app/analyst:${deskRun}.0.tag.app%2Fdesk`,
      ...more,
    }),
  ];
  const steps = [
    step(deskRun, 'agent:model:1', 0, 500, { toolCalls: [startCall] }),
    step(child, 'agent:model:1', 500, 700),
    step(child, 'agent:model:2', 1700, 2000),
  ];

  it('leaves out a wait the started agent has recorded, as it will once over', () => {
    const plan = planTimeline(buildThread('root', runs(live), steps, base + 3000));
    // 0 to 700, then 1700 to 3000.
    expect(measureTimeline(plan, base + 3000).total).toBe(2000);
  });
});

describe('timeline view', () => {
  const total = 100_000;

  it('has no window when zoomed out to everything, and never an empty one', () => {
    expect(zoomTo(total, -0.1, 1.2)).toBeUndefined();
    expect(zoomTo(total, 0, 0.6)).toEqual([0, 60_000]);
    const [a, b] = zoomTo(total, 0.3, 0.3) as [number, number];
    expect(b - a).toBeCloseTo(1);
  });

  it('pans by screen distance and stops at the ends', () => {
    const window = zoomTo(total, 0.2, 0.4) as [number, number];
    expect(placesOf(total, panBy(total, window, 0.1))[0]).toBeCloseTo(0.3);
    expect(placesOf(total, panBy(total, window, -5))).toEqual([0, expect.closeTo(0.2)]);
    expect(placesOf(total, panBy(total, window, 5))).toEqual([expect.closeTo(0.8), 1]);
  });

  it('keeps a window on the same work as live work grows, and follows without one', () => {
    const window = zoomTo(total, 0, 0.6) as [number, number];
    expect(placesOf(3 * total, window)).toEqual([0, expect.closeTo(0.2)]);
    expect(placesOf(3 * total, undefined)).toEqual([0, 1]);
  });

  it('chooses tick steps by the length in view', () => {
    expect([3000, 8000, 20_000, 45_000, 77_000, 141_000].map(tickStep)).toEqual([
      500, 1000, 2000, 5000, 15_000, 30_000,
    ]);
    expect(tickStep(1)).toBe(1);
    expect(tickStep(90)).toBe(20);
    expect(tickStep(3_600_000)).toBe(900_000);
  });

  it('spaces ticks evenly in work time, clear of the ends', () => {
    const ticks = axisTicks(total, undefined, 1000, 7);
    expect(ticks.map((t) => t.label)).toEqual(['15s', '30s', '45s', '1m', '1m 15s']);
    expect(ticks.map((t) => Math.round(t.x))).toEqual([150, 300, 450, 600, 750]);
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
    const nested = plan.blocks.find((b) => b.label === 'analyst');
    const trail = crumbsFor(plan, thread.runs, nested?.id ?? '');
    expect(trail?.run.id).toBe(deskRun);
    expect(trail?.parents.map((b) => b.label)).toEqual(['desk']);
    expect(runBlocks(plan, thread.runs, deskRun)).toEqual(
      plan.blocks.filter((b) => !b.runId.endsWith('C1')).map((b) => b.id)
    );
    const { work } = measureTimeline(plan, base + 5000);
    // The cut is where the next run starts: after 500ms and 300ms of turns.
    expect(work[plan.cuts[0] as number]).toBe(800);
  });
});

describe('playhead', () => {
  const frames = (head: { at: number; delay: number }, seconds: number, delay: number) => {
    let now = 10_000;
    const speeds: number[] = [];
    for (let i = 0; i < seconds * 60; i++) {
      now += 1000 / 60;
      const next = advancePlayhead(head, now, 1 / 60, delay);
      speeds.push((next.at - head.at) / (1000 / 60));
      head = next;
    }
    return { head, speeds, behind: now - head.at };
  };

  it('runs at the pace of the clock, a delay behind it', () => {
    const { speeds, behind } = frames({ at: 8000, delay: 2000 }, 2, 2000);
    expect(behind).toBeCloseTo(2000);
    expect(Math.max(...speeds)).toBeCloseTo(1);
    expect(Math.min(...speeds)).toBeCloseTo(1);
  });

  it('takes up a new delay without ever changing speed by more than a tenth', () => {
    const { speeds, behind } = frames({ at: 8000, delay: 2000 }, 60, 3000);
    expect(behind).toBeCloseTo(3000, -2);
    expect(Math.min(...speeds)).toBeGreaterThanOrEqual(0.899);
    expect(Math.max(...speeds)).toBeLessThanOrEqual(1.101);
  });

  it('jumps only when hopelessly out, as after a tab has slept', () => {
    const next = advancePlayhead({ at: 0, delay: 2000 }, 60_000, 0.1, 2000);
    expect(next.at).toBe(58_000);
  });

  it('covers the latest the reads have recently been, within bounds', () => {
    expect(playheadDelay([])).toBe(2000);
    expect(playheadDelay([900, 1600, 1200])).toBe(1900);
    expect(playheadDelay([100])).toBe(1500);
    expect(playheadDelay([9000])).toBe(4000);
  });

  const settle = (x: number, growth?: number) => {
    let fix = { x, v: 0 };
    let fastest = 0;
    let steps = 0;
    for (; fix.x !== 0 && steps < 3000; steps++) {
      const next = easeCorrection(fix, 1 / 60, growth);
      expect(Math.abs(next.x)).toBeLessThanOrEqual(Math.abs(fix.x));
      expect(next.x * x).toBeGreaterThanOrEqual(0);
      fastest = Math.max(fastest, Math.abs(next.v));
      fix = next;
    }
    return { left: fix.x, fastest, seconds: steps / 60 };
  };

  it('sets off gently once the thread is over', () => {
    const first = easeCorrection({ x: 2000, v: 0 }, 1 / 60);
    expect(2000 - first.x).toBeLessThan(10);
    let fix = first;
    for (let i = 0; i < 240 && fix.x !== 0; i++) fix = easeCorrection(fix, 1 / 60);
    expect(fix).toEqual({ x: 0, v: 0 });
  });

  it('eases a correction out slowly while live, without overshooting', () => {
    const { left, fastest, seconds } = settle(2000, 1);
    expect(left).toBe(0);
    expect(fastest).toBeLessThanOrEqual(200);
    expect(seconds).toBeGreaterThan(10);
  });

  it('closes any correction within seconds once the thread is over', () => {
    for (const x of [300, 3000, 60_000, -3000]) {
      const { left, seconds } = settle(x);
      expect(left).toBe(0);
      expect(seconds).toBeLessThan(8);
    }
  });

  it('never draws a call that nothing says is under way as running', () => {
    const thread = buildThread(
      'root',
      [run(deskRun, 'desk', 0, 0, { status: 'Running', ended_at: null })],
      [
        step(deskRun, 'agent:model:1', 0, 100, { toolCalls: [{ name: 'read_skill' }] }),
        step(deskRun, 'agent:model:2', 100, 300),
      ]
    );
    const tool = planTimeline(thread).blocks.find((b) => b.kind === 'tool');
    expect(tool).toMatchObject({ label: 'read_skill', tone: 'default' });
  });

  it('takes nothing back while a live thread is not growing', () => {
    expect(easeCorrection({ x: 2000, v: 0 }, 1 / 60, 0)).toEqual({ x: 2000, v: 0 });
    expect(easeCorrection({ x: 2000, v: -200 }, 1 / 60, 0).x).toBe(2000);
    const [slow, full] = [0.2, 1].map((growth) => easeCorrection({ x: 2000, v: -50 }, 1, growth));
    expect(slow?.v).toBe(-50);

    expect(full?.v).toBeGreaterThanOrEqual(-250);
    expect(easeCorrection({ x: -2000, v: 0 }, 1 / 60, 0).v).toBeGreaterThan(0);
  });
});

describe('keeping bars apart', () => {
  it('ends each bar of a row where the next one starts', () => {
    const [first, second, other] = keepApart([
      { item: 'a', row: 0, place: 0, end: 0.6 },
      { item: 'b', row: 0, place: 0.5, end: 0.8 },
      { item: 'c', row: 1, place: 0.2, end: 0.9 },
    ]);
    expect(first).toMatchObject({ end: 0.5, next: 0.5 });
    expect(second).toMatchObject({ place: 0.5, end: 0.8, next: Infinity });
    expect(other).toMatchObject({ place: 0.2, end: 0.9 });
  });

  it('never starts a bar before the one ahead of it', () => {
    const [first, second] = keepApart([
      { item: 'a', row: 0, place: 0.4, end: 0.6 },
      { item: 'b', row: 0, place: 0.3, end: 0.35 },
    ]);
    expect(first).toMatchObject({ place: 0.4, end: 0.4 });
    expect(second).toMatchObject({ place: 0.4, end: 0.4 });
  });
});

describe('timeline view modes', () => {
  const item: TimelineView = { mode: 'item', item: { type: 'block', id: 'tool' } };
  // A running item: it starts at 4s and ends wherever the work has got to.
  const running = (total: number) => () => [4000, total] as const;
  const range: TimelineView = { mode: 'range', window: [2000, 5000], band: [2500, 4500] };

  it('follows a running item as it grows, and rests on a finished one', () => {
    expect(windowOf(item, 10_000, running(10_000))).toEqual([4000, 10_000]);
    expect(windowOf(item, 20_000, running(20_000))).toEqual([4000, 20_000]);
    const done = () => [4000, 6000] as const;
    expect(windowOf(item, 10_000, done)).toEqual([4000, 6000]);
    expect(windowOf(item, 20_000, done)).toEqual([4000, 6000]);
  });

  it('keeps a dragged range where it is, and everything as everything', () => {
    expect(windowOf(range, 20_000, running(20_000))).toEqual([2000, 5000]);
    expect(windowOf({ mode: 'all' }, 20_000, running(20_000))).toBeUndefined();
  });

  it('turns an item into a fixed range once panned by hand', () => {
    const window = windowOf(item, 10_000, running(10_000));
    const panned = panView(item, 10_000, window, -0.1);
    expect(panned).toMatchObject({ mode: 'range', window: [expect.closeTo(3000), 9000] });
    expect(windowOf(panned, 20_000, running(20_000))).toEqual([expect.closeTo(3000), 9000]);
    // Nowhere to go: it goes on following.
    expect(panView(item, 10_000, window, 0.5)).toBe(item);
    expect(panView(range, 10_000, [2000, 5000], 0.1)).toMatchObject({ band: [2500, 4500] });
  });

  it('still names what was picked after sliding away from it', () => {
    const window = windowOf(item, 10_000, running(10_000));
    const once = panView(item, 10_000, window, -0.1);
    const twice = panView(once, 10_000, (once as { window: typeof window }).window, -0.1);
    expect(twice).toMatchObject({ mode: 'range', item: (item as { item: object }).item });
  });

  it('restores the mode on Back, so a running item is followed again', () => {
    let history = visit(newHistory(), item);
    history = visitPan(history, { mode: 'range', window: [3000, 9000] });
    history = visitPan(history, { mode: 'range', window: [2000, 8000] });
    expect(history.entries).toHaveLength(3);
    const back = history.entries[history.at - 1] as TimelineView;
    expect(windowOf(back, 30_000, running(30_000))).toEqual([4000, 30_000]);
  });

  it('does not record the same view twice, and drops what was ahead', () => {
    let history = visit(visit(newHistory(), item), { ...item });
    expect(history.entries).toHaveLength(2);
    history = visit({ ...history, at: 0 }, range);
    expect(history.entries).toEqual([{ mode: 'all' }, range]);
    expect(sameView(range, { ...range, band: undefined } as TimelineView)).toBe(false);
  });
});
