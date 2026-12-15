// @vitest-environment jsdom
import { cleanup, renderHook, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { PropsWithChildren } from 'react';
import { afterEach, expect, it, vi } from 'vitest';
import { useApps } from './useApps';

const canQuery = vi.hoisted(() => vi.fn(() => true));
vi.mock('@/queries/usePermissions', () => ({ useCanQuery: canQuery }));
const toPromise = vi.hoisted(() => vi.fn());
vi.mock('urql', () => ({
  useClient: () => ({ query: () => ({ toPromise }) }),
}));

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  canQuery.mockReturnValue(true);
});

function app(name: string, method: string) {
  return {
    id: name,
    externalID: name,
    functionCount: 0,
    isArchived: false,
    name,
    method,
    isParentArchived: false,
    sdkFeatureReadiness: {},
    latestSync: {
      id: `${name}-sync`,
      lastSyncedAt: '2026-12-10T00:00:00Z',
      status: 'success',
    },
    functions: [],
  };
}

it('marks only serve apps deployed on Inngest as deployed on Inngest', async () => {
  toPromise.mockResolvedValue({
    data: {
      environment: {
        apps: [
          app('hosted', 'INNGEST_SERVE'),
          app('self-hosted', 'SERVE'),
          app('worker', 'CONNECT'),
        ],
      },
    },
  });
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const { result } = renderHook(
    () => useApps({ envID: 'env', isArchived: false, userId: 'user' }),
    {
      wrapper: ({ children }: PropsWithChildren) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  await waitFor(() => expect(result.current.data).toHaveLength(3));
  expect(
    result.current.data?.map(({ name, isDeployedOnInngest }) => [
      name,
      isDeployedOnInngest,
    ]),
  ).toEqual([
    ['hosted', true],
    ['self-hosted', false],
    ['worker', false],
  ]);
  client.clear();
});

it('keeps the app when functions are omitted', async () => {
  canQuery.mockReturnValue(false);
  toPromise.mockResolvedValue({
    data: {
      environment: {
        apps: [{ ...app('preview', 'SERVE'), functions: undefined }],
      },
    },
  });
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const { result } = renderHook(
    () => useApps({ envID: 'env', isArchived: false, userId: 'user' }),
    {
      wrapper: ({ children }: PropsWithChildren) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    },
  );
  await waitFor(() => expect(result.current.data?.[0]?.name).toBe('preview'));
  expect(result.current.data?.[0]?.functions).toBeUndefined();
  client.clear();
});
