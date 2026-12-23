import { describe, expect, it } from 'vitest';

import { createThreadReader, pageSize, runsOfThread, type StepsAfter } from './threadReader';
import type { ThreadRunRow, ThreadStepRow } from './threadTypes';

const base = 1_800_000_000_000;

// A stand-in for Insights: answers the reader's queries from arrays that a
// test can add to between reads, and records what was asked for.
function source() {
  const runs: ThreadRunRow[] = [];
  const steps: ThreadStepRow[] = [];
  const asked: Array<{ runIds: string[]; after?: StepsAfter; rows: number }> = [];
  const order = (s: ThreadStepRow) => [s.ended_at ?? '9', s.run_id, s.id].join('|');
  const read = createThreadReader('root', {
    runs: async () => runs.map((run) => ({ ...run })),
    steps: async (runIds, after) => {
      const rows = steps
        .filter((s) => runIds.includes(s.run_id))
        .filter((s) => {
          if (!after || s.ended_at === null) return true;
          if (after.id === undefined) return Number(s.ended_at) >= after.endedAt;
          return order(s) > [after.endedAt, after.runId, after.id].join('|');
        })
        .sort((a, b) => (order(a) < order(b) ? -1 : 1))
        .slice(0, pageSize);
      asked.push({ runIds, after, rows: rows.length });
      return rows;
    },
  });
  const addRun = (id: string, endedAt: number | null) =>
    runs.push({
      id,
      function_slug: 'app-desk',
      app_name: 'app',
      status: endedAt === null ? 'Running' : 'Completed',
      queued_at: String(base),
      started_at: String(base),
      ended_at: endedAt === null ? null : String(endedAt),
      thread_key: 'root',
      error: null,
    });
  const addTurn = (runId: string, n: number, endedAt: number) =>
    steps.push({
      run_id: runId,
      id: `agent:model:${n}`,
      name: '',
      type: 'run',
      attempt: 0,
      status: 'Completed',
      started_at: String(endedAt - 1),
      ended_at: String(endedAt),
      output: '{}',
      error: null,
    });
  return { read, runs, asked, addRun, addTurn };
}

describe('createThreadReader', () => {
  it('pages until it has every step, including steps that ended together', async () => {
    const s = source();
    s.addRun('r1', base + 10);
    for (let i = 0; i < 2500; i++) s.addTurn('r1', i, base + Math.floor(i / 1500));
    const thread = await s.read(base + 1_000_000);
    expect(thread?.turns).toBe(2500);
    expect(thread?.truncated).toBe(false);
    expect(s.asked).toHaveLength(3);
  });

  it('stops at the ceiling and says the thread is cut short', async () => {
    const s = source();
    s.addRun('r1', base + 10);
    for (let i = 0; i < 12_000; i++) s.addTurn('r1', i, base + i);
    const thread = await s.read(base + 1_000_000);
    expect(thread?.turns).toBe(10_000);
    expect(thread?.truncated).toBe(true);
  });

  it('only fetches what is new while a run is going', async () => {
    const s = source();
    s.addRun('r1', null);
    for (let i = 0; i < 500; i++) s.addTurn('r1', i, base + i * 1000);
    await s.read(base + 500_000);
    s.addTurn('r1', 500, base + 500_000);
    const thread = await s.read(base + 501_000);
    expect(thread?.turns).toBe(501);
    expect(s.asked.at(-1)?.rows).toBeLessThan(40);
  });

  it('picks up a slow step that lands after later ones', async () => {
    const s = source();
    s.addRun('r1', null);
    s.addTurn('r1', 1, base + 50_000);
    await s.read(base + 50_000);
    s.addTurn('r1', 2, base + 30_000);
    expect((await s.read(base + 51_000))?.turns).toBe(2);
  });

  it('reads a finished run in full once more, catching a very late step', async () => {
    const s = source();
    s.addRun('r1', base + 100_000);
    s.addTurn('r1', 1, base + 100_000);
    await s.read(base + 100_500);
    s.addTurn('r1', 2, base + 1000);
    expect((await s.read(base + 101_000))?.turns).toBe(1);
    expect((await s.read(base + 131_000))?.turns).toBe(2);
  });

  it('asks for no steps, and returns the same thread, once everything has settled', async () => {
    const s = source();
    s.addRun('r1', base);
    s.addTurn('r1', 1, base);
    const first = await s.read(base + 1_000_000);
    const asked = s.asked.length;
    expect(await s.read(base + 1_005_000)).toBe(first);
    expect(s.asked).toHaveLength(asked);
  });

  it('reads all of a run that appears later, even if its steps are old', async () => {
    const s = source();
    s.addRun('r1', null);
    s.addTurn('r1', 1, base + 200_000);
    await s.read(base + 200_000);
    s.addRun('r2', null);
    s.addTurn('r2', 1, base + 1000);
    expect((await s.read(base + 201_000))?.turns).toBe(2);
  });
});

describe('runsOfThread', () => {
  const id = (n: number) => `01MAHRC80N9JWRJTXCC2GJ8DA${n}`;
  const row = (n: number, function_slug: string, thread_key: string) =>
    ({ id: id(n), function_slug, thread_key } as ThreadRunRow);
  const child = `app/enrichment:${id(1)}.0.tag.app%2Flead`;
  const rows = [
    row(1, 'app-lead', 'conv'),
    row(2, 'app-enrichment', child),
    row(3, 'app-helper', `app/helper:${id(2)}.1.tag.app%2Fenrichment`),
    row(4, 'app-support', `app/support:${id(1)}.2.tag.app%2Flead`),
    // Woken by the child's reply.
    row(5, 'app-lead', child),
  ];

  it('keeps the whole conversation when opened by its own key', () => {
    expect(runsOfThread('conv', 'conv', rows)).toEqual(rows);
  });

  it('keeps a started thread and what it started, however deep', () => {
    expect(runsOfThread(child, 'conv', rows).map((r) => r.id)).toEqual([id(2), id(3)]);
  });
});
