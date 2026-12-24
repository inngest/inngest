import { describe, expect, it, vi } from 'vitest';
import type { InngestAPIFetch } from '@/queries/useInngestAPIFetch';
import { fetchLogPage } from './restLogs';
import { logWindows } from './useComputeLogs';

const start = Date.parse('2026-12-16T09:00:00Z');
const range = { start, end: start + 300000 };
const signal = new AbortController().signal;
const instanceId = '398ac941-51d5-4cf3-9024-20dec9d5a5a4';
const buildId = '4870384f-eb8a-4f34-883f-f63ec9b11902';
const line = {
  instanceId,
  timestamp: '2026-12-16T09:01:00.123456789Z',
  kind: 'APP',
  stream: 'STDERR',
  body: '',
  partial: false,
};
const reply = (data: unknown[], page: object) =>
  vi
    .fn<InngestAPIFetch>()
    .mockImplementation(async () => Response.json({ data, page }));

describe('Compute REST logs', () => {
  it('passes v2 filters, search text, bounds and the opaque cursor without leaking UI fields', async () => {
    const fetch = reply([], { hasMore: false });
    const result = await fetchLogPage(
      fetch,
      {
        ...range,
        kind: 'sandbox',
        stream: 'stdout',
        instanceID: instanceId,
        buildID: buildId,
        search: 'foo & bar+?',
      },
      signal,
      'a+b/c=',
    );
    const [path, init] = fetch.mock.calls[0];
    const url = new URL(path, 'https://api.example.com');
    expect(url.pathname).toBe('/v2/compute/logs');
    expect(Object.fromEntries(url.searchParams)).toEqual({
      from: '2026-12-16T09:00:00.000Z',
      until: '2026-12-16T09:05:00.000Z',
      instanceId,
      buildId,
      search: 'foo & bar+?',
      limit: '200',
      cursor: 'a+b/c=',
      kind: 'SANDBOX',
      stream: 'STDOUT',
    });
    expect(init?.signal).toBe(signal);
    expect(result).toEqual({ lines: [], nextCursor: undefined });
  });
  it('keeps API order, raw text, duplicates and fragments for tied timestamps', async () => {
    const raw = '{"msg":"COMPUTE_LOG_KIND_BUILD"}';
    const fetch = reply(
      [
        line,
        { ...line, kind: 'BUILD', stream: 'STDOUT', partial: true, body: raw },
        line,
        { ...line, kind: 'DEPLOY' },
        { ...line, kind: 'SANDBOX' },
      ],
      { hasMore: true, cursor: 'next' },
    );
    const page = await fetchLogPage(fetch, range, signal);
    expect(page.nextCursor).toBe('next');
    expect(page.lines.map((row) => row.kind)).toEqual([
      'app',
      'build',
      'app',
      'deploy',
      'sandbox',
    ]);
    expect(page.lines[0]).toMatchObject({
      instanceID: instanceId,
      body: '',
      stream: 'stderr',
    });
    expect(page.lines[1]).toMatchObject({
      timestamp: line.timestamp,
      stream: 'stdout',
      body: raw,
      partial: true,
    });
  });
  it('never sends a window over seven days or drops an instance restriction', async () => {
    const fetch = vi.fn<InngestAPIFetch>();
    for (const [from, until] of Object.values(logWindows)) {
      expect(from - until).toBeLessThanOrEqual(7 * 86400000);
      expect(from).toBeLessThanOrEqual(30 * 86400000);
      expect(from).toBeGreaterThan(until);
    }
    await expect(
      fetchLogPage(fetch, { start, end: start + 7 * 86400000 + 1 }, signal),
    ).rejects.toThrow();
    await expect(
      fetchLogPage(fetch, { ...range, instanceIDs: [] }, signal),
    ).rejects.toThrow();
    expect(fetch).not.toHaveBeenCalled();
  });
  it.each([401, 403, 404, 429, 501])(
    'keeps HTTP %i distinct from an empty page',
    async (status) => {
      await expect(
        fetchLogPage(async () => new Response(null, { status }), range, signal),
      ).rejects.toThrow();
    },
  );
  it('rejects a missing cursor instead of silently truncating logs', async () => {
    await expect(
      fetchLogPage(reply([], { hasMore: true }), range, signal),
    ).rejects.toThrow();
  });
});

it('limits deployment output to build and sync unless a stage is selected', async () => {
  const fetch = reply([], { hasMore: false });
  for (const kind of [undefined, 'deploy'] as const) {
    await fetchLogPage(
      fetch,
      { ...range, buildID: buildId, kind },
      signal,
      undefined,
      true,
    );
  }
  expect(
    fetch.mock.calls.map(([path]) =>
      new URL(path, 'https://api.example.com').searchParams.getAll('kind'),
    ),
  ).toEqual([['BUILD', 'DEPLOY'], ['DEPLOY']]);
});
