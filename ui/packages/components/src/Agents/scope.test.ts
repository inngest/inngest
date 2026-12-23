import { describe, expect, it } from 'vitest';

import { buildThread, planTimeline } from './buildThread';
import { scopeOf } from './scope';
import { matchingKeys, noFilters } from './threadShared';
import type { ThreadRunRow, ThreadStepRow } from './threadTypes';

const base = Date.parse('2026-12-22T10:00:00Z');
const at = (ms: number) => new Date(base + ms).toISOString();
const lead = '01AAAAAAAAAAAAAAAAAAAAAAA0';
const later = '01AAAAAAAAAAAAAAAAAAAAAAA9';

const run = (id: string, agent: string, from: number, to: number, key = 'root') =>
  ({
    id,
    function_slug: `app-${agent}`,
    app_name: 'app',
    status: 'Completed',
    queued_at: at(from),
    started_at: at(from),
    ended_at: at(to),
    thread_key: key,
    error: null,
  } satisfies ThreadRunRow);

const step = (run_id: string, id: string, from: number, to: number, output = {}, attempt = 0) =>
  ({
    run_id,
    id,
    name: id,
    type: 'run',
    attempt,
    status: 'Completed',
    started_at: at(from),
    ended_at: at(to),
    output: JSON.stringify(output),
    error: null,
  } satisfies ThreadStepRow);

const start = (address: string) => ({ name: 'start_agent', input: { address } });
const helper = (n: number) => `01AAAAAAAAAAAAAAAAAAAAAAB${n}`;

// The lead searches, then starts two helpers side by side: one fetches twice
// before it works, the other scores. A second run follows after a long wait.
const thread = buildThread(
  'root',
  [
    run(lead, 'lead', 0, 3000),
    run(helper(0), 'fetcher', 1200, 2800, `app/fetcher:${lead}.0.tag.app%2Flead`),
    run(helper(1), 'scorer', 1200, 2000, `app/scorer:${lead}.1.tag.app%2Flead`),
    run(later, 'lead', 60_000, 61_000),
  ],
  [
    step(lead, 'agent:model:0', 0, 500, { toolCalls: [{ name: 'search' }] }),
    step(lead, 'agent:0.0:search', 500, 900),
    step(lead, 'agent:model:1', 900, 1100, {
      toolCalls: [start('app/fetcher'), start('app/scorer')],
    }),
    step(lead, `agent:1.0:start_agent:sent:${lead}.0:send`, 1100, 1110),
    step(lead, `agent:1.1:start_agent:sent:${lead}.1:send`, 1110, 1120),
    step(helper(0), 'agent:model:0', 1200, 1400, { toolCalls: [{ name: 'web_fetch' }] }),
    { ...step(helper(0), 'agent:0.0:web_fetch', 1400, 1800), status: 'Errored' },
    step(helper(0), 'agent:0.0:web_fetch', 2000, 2700, {}, 1),
    step(helper(1), 'agent:model:0', 1200, 1500, { toolCalls: [{ name: 'score' }] }),
    step(helper(1), 'agent:0.0:score', 1500, 1900),
    step(later, 'agent:model:0', 60_000, 61_000, { text: 'Done' }),
  ],
  base + 70_000
);
const plan = planTimeline(thread);
const now = base + 70_000;
const block = (label: string, n = 0) => plan.blocks.filter((b) => b.label === label)[n]!;
const zoom = (id: string) =>
  scopeOf(thread, plan, { mode: 'item', item: { type: 'block', id } }, now)!;
const shown = (keys: Set<string>) => {
  const kept = matchingKeys(thread, noFilters, keys)!;
  const calls = thread.runs.flatMap((r) =>
    r.items.flatMap((item) => (item.kind === 'turn' ? item.toolCalls : []))
  );
  return {
    calls: calls
      .filter((c) => kept.has(c.key))
      .map((c) => c.agentAddress?.split('/')[1] ?? c.name)
      .sort(),
    runs: thread.runs.filter((r) => kept.has(r.key)).map((r) => r.agent),
  };
};

describe('scopeOf', () => {
  it('is nothing when the whole thread is on screen', () => {
    expect(scopeOf(thread, plan, { mode: 'all' }, now)).toBeUndefined();
  });

  it('keeps one attempt of a nested call and only what led to it', () => {
    const scope = zoom(block('web_fetch', 1).id);
    expect(scope.label).toBe('web_fetch, attempt 2');
    expect(scope.focus).toMatch(/:attempt:1$/);
    expect(shown(scope.keys)).toEqual({
      calls: ['fetcher', 'web_fetch'],
      runs: ['lead', 'fetcher'],
    });
    // The agent's row and the call's own are open, or the attempt is not seen.
    expect(scope.open.size).toBeGreaterThanOrEqual(2);
  });

  it('keeps all of a started agent, without the one beside it', () => {
    const scope = zoom(block('fetcher').id);
    expect(shown(scope.keys)).toEqual({
      calls: ['fetcher', 'web_fetch'],
      runs: ['lead', 'fetcher'],
    });
    expect(scope.open.has(scope.focus!)).toBe(true);
  });

  it('keeps following an agent picked while it waited to start', () => {
    const { id } = block('scorer');
    expect(zoom(`${id}:queued`).focus).toBe(zoom(id).focus);
  });

  it('keeps everything of a run', () => {
    const scope = scopeOf(thread, plan, { mode: 'item', item: { type: 'run', id: lead } }, now)!;
    expect(shown(scope.keys).calls).toEqual(['fetcher', 'score', 'scorer', 'search', 'web_fetch']);
    expect(shown(scope.keys).runs).toEqual(['lead', 'fetcher', 'scorer']);
  });

  it('keeps what worked during a range, measured without the waits', () => {
    const range = (from: number, to: number) =>
      shown(scopeOf(thread, plan, { mode: 'range', window: [from, to] }, now)!.keys);
    expect(range(520, 880)).toEqual({ calls: ['search'], runs: ['lead'] });
    // The minute between the runs takes no width.
    expect(range(3000, 4000).runs).toEqual(['lead']);
  });

  it('narrows further with the filters', () => {
    const scope = scopeOf(thread, plan, { mode: 'item', item: { type: 'run', id: lead } }, now)!;
    const kept = matchingKeys(thread, { ...noFilters, tool: 'score' }, scope.keys)!;
    expect(thread.runs.filter((r) => kept.has(r.key)).map((r) => r.agent)).toEqual([
      'lead',
      'scorer',
    ]);
  });
});
