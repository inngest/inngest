// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { renderHook, waitFor, act } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import type { InngestAPIFetch } from '@/queries/useInngestAPIFetch';
import { useComputeLogs } from './useComputeLogs';

it('keeps cursor bounds fixed, refreshes the window, and isolates environments', async () => {
  const start = Date.parse('2026-12-16T18:01:00Z');
  const clock = vi.spyOn(Date, 'now').mockReturnValue(start);
  const client = new QueryClient();
  const apiFetch = vi.fn<InngestAPIFetch>(async (path) => {
    const second = path.includes('cursor=next');
    return Response.json({
      data: [
        {
          timestamp: '2026-12-16T18:00:00Z',
          instanceId: '398ac941-51d5-4cf3-9024-20dec9d5a5a4',
          kind: 'APP',
          stream: 'STDERR',
          body: second ? 'second' : 'first',
        },
      ],
      page: second ? { hasMore: false } : { hasMore: true, cursor: 'next' },
    });
  });
  const { result, rerender, unmount } = renderHook(
    (environmentID: string) =>
      useComputeLogs({
        source: { environmentID, apiFetch },
        period: 'Last 5 minutes',
        errorsOnly: false,
        paused: false,
      }),
    {
      initialProps: 'production',
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  try {
    await waitFor(() => expect(result.current.isSuccess).toBe(true));
    expect(result.current.pollingAvailable).toBe(true);
    clock.mockReturnValue(start + 10000);
    await act(async () => {
      await result.current.fetchNextPage();
    });
    await waitFor(() =>
      expect(result.current.lines.map((l) => l.body)).toEqual([
        'first',
        'second',
      ]),
    );
    expect(apiFetch.mock.calls[1][0]).toBe(
      apiFetch.mock.calls[0][0] + '&cursor=next',
    );
    expect(result.current.pollingAvailable).toBe(false);
    await act(async () => {
      await result.current.refetch();
    });
    expect(apiFetch.mock.calls[2][0]).not.toBe(apiFetch.mock.calls[0][0]);
    expect(apiFetch.mock.calls[3][0]).toBe(
      apiFetch.mock.calls[2][0] + '&cursor=next',
    );
    rerender('staging');
    expect(result.current.lines).toEqual([]);
    await waitFor(() => expect(result.current.lines.length).toBe(1));
    expect(apiFetch.mock.calls[4][0]).not.toContain('cursor=');
  } finally {
    clock.mockRestore();
    unmount();
    client.clear();
  }
});
