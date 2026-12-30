// @vitest-environment jsdom
import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { PropsWithChildren } from 'react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { useAppsEmptyState } from './useAppsEmptyState';

const mocks = vi.hoisted(() => ({ inventory: vi.fn(), access: vi.fn() }));
vi.mock('urql', () => ({
  useClient: () => ({ query: () => ({ toPromise: mocks.inventory }) }),
  useQuery: mocks.access,
}));
vi.mock('@clerk/tanstack-react-start', () => ({
  useOrganization: () => ({
    organization: { id: 'org', publicMetadata: { accountID: 'acct' } },
  }),
}));
vi.mock('@/components/Environments/environment-context', () => ({
  useEnvironment: () => ({ id: 'env' }),
}));
vi.mock('@/components/Onboarding/data', () => ({
  GetProductionAppsDocument: {},
}));

function inventory(apps: object[] = [], unattachedSyncs: object[] = []) {
  return { data: { environment: { apps, unattachedSyncs } } };
}
function access(status: string, id = 'acct') {
  return [{ data: { account: { id, computeVerification: { status } } } }];
}
function setup(slug = 'production', archived = false) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const result = renderHook(() => useAppsEmptyState(slug, archived), {
    wrapper: ({ children }: PropsWithChildren) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  });
  return { ...result, client };
}
beforeEach(() => {
  mocks.inventory.mockResolvedValue(inventory());
  mocks.access.mockReturnValue(access('REQUIRED'));
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.clearAllMocks();
});

it.each(['REQUIRED', 'VERIFIED'])(
  'shows Compute for an empty Production environment with status %s',
  async (status) => {
    mocks.access.mockReturnValue(access(status));
    const { result } = setup();
    await waitFor(() =>
      expect(result.current.compute).toEqual({ accountID: 'acct', status }),
    );
  },
);

it.each(
  [
    access('EXEMPT'),
    access('NOT_ELIGIBLE'),
    access('SUSPENDED'),
    access('VERIFIED', 'previous-account'),
    [{ error: true }],
  ].map((response) => ({ response })),
)(
  'falls back to existing onboarding when eligibility is unconfirmed',
  async ({ response }) => {
    mocks.access.mockReturnValue(response);
    const { result } = setup();
    await waitFor(() => expect(result.current.displayOnboarding).toBe(true));
    expect(result.current.compute).toBeNull();
  },
);

it('does not interpret a failed Apps read as an empty environment', async () => {
  mocks.inventory.mockResolvedValue({ error: new Error('unavailable') });
  const { result } = setup();
  await waitFor(() => expect(result.current.isLoading).toBe(false));
  expect(result.current.compute).toBeNull();
  expect(result.current.displayOnboarding).toBe(false);
});

it.each([
  ['branch', false],
  ['production', true],
] as const)(
  'suppresses promotion in %s, archived=%s',
  async (slug, archived) => {
    const { result } = setup(slug, archived);
    await waitFor(() => expect(result.current.isLoading).toBe(false));
    expect(result.current.compute).toBeNull();
  },
);

it.each([
  inventory([{ id: 'app' }]),
  inventory([], [{ lastSyncedAt: 'today' }]),
])(
  'leaves onboarding when the refreshed inventory contains an app or sync',
  async (next) => {
    const { result, client } = setup();
    await waitFor(() => expect(result.current.compute).toBeTruthy());
    mocks.inventory.mockResolvedValue(next);
    await act(() => client.refetchQueries());
    await waitFor(() => expect(result.current.displayOnboarding).toBe(false));
    expect(result.current.compute).toBeNull();
  },
);

it('holds the skeleton while eligibility is loading', async () => {
  mocks.access.mockReturnValue([{ fetching: true }]);
  const { result, rerender } = setup();
  await waitFor(() => expect(result.current.displayOnboarding).toBe(true));
  expect(result.current.isLoading).toBe(true);
  mocks.access.mockReturnValue(access('VERIFIED'));
  rerender();
  expect(result.current.isLoading).toBe(false);
  expect(result.current.compute).toBeTruthy();
});

it('polls only while the Compute guide is shown', async () => {
  const { result, rerender } = setup();
  await waitFor(() => expect(result.current.compute).toBeTruthy());
  mocks.access.mockReturnValue(access('NOT_ELIGIBLE'));
  rerender();
  vi.useFakeTimers();
  mocks.access.mockReturnValue(access('VERIFIED'));
  rerender();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(5000);
  });
  expect(mocks.inventory).toHaveBeenCalledTimes(2);
  mocks.access.mockReturnValue(access('NOT_ELIGIBLE'));
  rerender();
  await act(async () => {
    await vi.advanceTimersByTimeAsync(5000);
  });
  expect(mocks.inventory).toHaveBeenCalledTimes(2);
});
