import { describe, expect, it } from 'vitest';

import { askedKey } from './ThreadsTable';
import {
  cloudThreadsScope,
  defaultThreadFilters,
  defaultThreadSort,
  devServerThreadsScope,
  fromThreadSearch,
  threadTotalsSql,
  threadsSql,
  toThreadSearch,
  toThreadSummaries,
  type ThreadsRow,
} from './threadsQuery';

const now = Date.parse('2026-12-22T10:00:00Z');

function row(more: Partial<ThreadsRow>): ThreadsRow {
  return {
    thread: 't',
    runs: 1,
    failed_runs: 0,
    open_runs: 0,
    last_status: 'Completed',
    lead_agent: 'app-desk',
    app: 'app',
    run_ms: 1,
    first_queued_at: '',
    last_activity_at: '',
    ...more,
  };
}

describe('thread status', () => {
  it.each([
    [{ last_status: 'Completed' }, 'Completed'],
    [{ last_status: 'Failed' }, 'Failed'],
    [{ last_status: 'Cancelled' }, 'Cancelled'],
    [{ last_status: 'Failed', open_runs: 1 }, 'Running'],
  ])('%o is %s', (more, status) => {
    expect(toThreadSummaries([row(more)], [])[0]?.status).toBe(status);
  });

  it('keeps cancelled threads out of the completed filter', () => {
    const sql = (status: string) =>
      threadsSql(
        devServerThreadsScope,
        { ...defaultThreadFilters, status },
        defaultThreadSort,
        now
      );
    expect(sql('Completed')).toContain("last_status NOT IN ('Failed', 'Cancelled')");
    expect(sql('Cancelled')).toContain("last_status = 'Cancelled'");
  });
});

describe('threads SQL', () => {
  it('escapes what was typed into the search box', () => {
    const filters = { ...defaultThreadFilters, search: "a'b\\" };
    expect(threadsSql(devServerThreadsScope, filters, defaultThreadSort, now)).toContain(
      "positionCaseInsensitive(thread, 'a\\'b\\\\')"
    );
  });

  it('narrows to threads that called the tool', () => {
    const filters = { ...defaultThreadFilters, tool: "web'fetch" };
    expect(threadsSql(devServerThreadsScope, filters, defaultThreadSort, now)).toContain(
      "= 'web\\'fetch')"
    );
  });

  it('counts by status without letting the status filter narrow the totals', () => {
    const sql = threadTotalsSql(
      cloudThreadsScope,
      { ...defaultThreadFilters, status: 'Failed' },
      now
    );
    expect(sql).toContain("countIf(open_runs = 0 AND last_status = 'Failed') AS matching");
    expect(sql.split('FROM (')[1]).not.toContain("last_status = 'Failed'");
  });

  it('round-trips filters and sort through the URL', () => {
    const filters = {
      time: '7d',
      status: 'Cancelled',
      agent: 'app-desk',
      search: 'x',
      tool: 'web_fetch',
    };
    const sort = { id: 'runs' as const, desc: false };
    expect(fromThreadSearch(toThreadSearch(filters, sort))).toEqual({ filters, sort });
  });
});

describe('threads another agent started', () => {
  const own = { ...defaultThreadFilters, agent: 'app-desk', includeAsked: true };
  const sql = (more: object, scope = devServerThreadsScope) =>
    threadsSql(scope, { ...own, ...more }, defaultThreadSort, now);

  it("lists both kinds on an agent's own page", () => {
    expect(sql({})).toContain('UNION ALL');
    expect(sql({})).toContain("function_slug = 'app-desk'");
  });

  it('lists one kind when asked for one', () => {
    expect(sql({ startedBy: 'events' })).not.toContain('UNION ALL');
    expect(sql({ startedBy: 'events' })).not.toContain('parent_thread, ');
    expect(sql({ startedBy: 'agent' })).not.toContain('UNION ALL');
    expect(sql({ startedBy: 'agent' })).toContain('AS parent_thread');
  });

  it('leaves the main list and Cloud to top-level threads', () => {
    expect(sql({ includeAsked: false })).not.toContain('parent_thread');
    expect(sql({}, cloudThreadsScope)).not.toContain('parent_thread');
  });

  it('keeps the choice in the URL', () => {
    const filters = { ...defaultThreadFilters, startedBy: 'agent' };
    const search = toThreadSearch(filters, defaultThreadSort);
    expect(search.by).toBe('agent');
    expect(fromThreadSearch(search).filters.startedBy).toBe('agent');
    expect(fromThreadSearch({ by: 'nonsense' }).filters.startedBy).toBeUndefined();
  });

  it("says who asked, from the thread's key", () => {
    const thread = 'app/desk:01MAHY6P0CVFKS17PKE94F9KTA.1.f38328ee22d0c2d9.app%2Flead';
    const rows = [row({ thread, parent_thread: 'conv_1' }), row({})];
    const [nested, top] = toThreadSummaries(rows, []);
    expect(nested).toMatchObject({ askedBy: 'app/lead', parentThread: 'conv_1' });
    expect(top?.askedBy).toBeUndefined();
  });
});

describe('askedKey', () => {
  it('keeps what tells two asked-for threads apart', () => {
    expect(askedKey('app/support:01MAHYV0Y5GF0S9W92K01JK9Y1.2.9ffc46a0f27f104a.app%2Flead')).toBe(
      '01MAHYV0…K9Y1.2'
    );
    expect(askedKey('my-own-key')).toBe('my-own-key');
  });
});
