// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { Apps } from './Apps';

const mocks = vi.hoisted(() => ({
  slug: 'production',
  accountID: 'account',
  query: vi.fn(),
  apps: vi.fn(),
}));
vi.mock('urql', () => ({ useQuery: mocks.query }));
vi.mock('./EmptyAppsCard', () => ({
  EmptyActiveCard: () => null,
  EmptyArchivedCard: () => null,
}));
vi.mock('./AppFAQ', () => ({ default: () => null }));
vi.mock('./useApps', () => ({
  useApps: mocks.apps,
}));
vi.mock('./AppCards', () => ({ default: () => <div>Existing app</div> }));
vi.mock('./useUnattachedSyncs', () => ({
  useLatestUnattachedSync: () => ({}),
}));
vi.mock('../Environments/environment-context', () => ({
  useEnvironment: () => ({ id: 'env', slug: mocks.slug }),
}));
vi.mock('@clerk/tanstack-react-start', () => ({
  useAuth: () => ({ userId: 'user', orgId: 'org' }),
  useOrganization: () => ({
    organization: { publicMetadata: { accountID: mocks.accountID } },
  }),
  useUser: () => ({ user: { externalId: 'user' } }),
}));
function result(status: string, fetching = false, error = false) {
  return [
    {
      fetching,
      error,
      data: {
        account: { id: mocks.accountID, computeVerification: { status } },
      },
    },
  ];
}
const guide = () => screen.queryByRole('link', { name: /view setup guide/i });
beforeEach(() => {
  mocks.slug = 'production';
  mocks.accountID = 'account';
  mocks.apps.mockReturnValue({ data: [{ id: 'existing' }] });
  mocks.query.mockReturnValue(result('VERIFIED'));
  vi.stubGlobal(
    'IntersectionObserver',
    class {
      observe() {}
      disconnect() {}
    },
  );
});
afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.unstubAllGlobals();
});

it.each(['REQUIRED', 'VERIFIED'])(
  'waits for %s before showing the card above any active app',
  (status) => {
    mocks.query.mockReturnValue(result(status, true));
    const { rerender } = render(<Apps />);
    expect(guide()).toBeNull();
    expect(screen.getByText('Existing app')).toBeTruthy();
    mocks.query.mockReturnValue(result(status));
    rerender(<Apps />);
    expect(guide()).toBeTruthy();
    rerender(<Apps isArchived />);
    expect(guide()).toBeNull();
    mocks.apps.mockReturnValue({ data: [] });
    rerender(<Apps />);
    expect(guide()).toBeNull();
  },
);

it.each([
  ['REQUIRED', '/verify?account_id=account&source=dashboard'],
  ['VERIFIED', null],
])('links a %s account to verification', (status, href) => {
  mocks.query.mockReturnValue(result(status));
  render(<Apps />);
  const verify = screen.queryByRole('link', { name: 'Verify account' });
  expect(verify?.getAttribute('href') ?? null).toBe(href);
  expect(guide()).toBeTruthy();
});

it('hides the card for excluded, failed and mismatched accounts', () => {
  mocks.query.mockReturnValue(result('NOT_ELIGIBLE'));
  const { rerender } = render(<Apps />);
  expect(guide()).toBeNull();
  mocks.query.mockReturnValue(result('VERIFIED', false, true));
  rerender(<Apps />);
  expect(guide()).toBeNull();
  mocks.query.mockReturnValue(result('REQUIRED'));
  mocks.accountID = 'other';
  rerender(<Apps />);
  expect(guide()).toBeNull();
});

it('keeps dismissal scoped to the account across reloads and account switches', () => {
  const { unmount } = render(<Apps />);
  fireEvent.click(
    screen.getByRole('button', { name: 'Dismiss hosting suggestion' }),
  );
  unmount();
  const { rerender } = render(<Apps />);
  expect(guide()).toBeNull();
  mocks.accountID = 'other';
  mocks.query.mockReturnValue(result('VERIFIED'));
  rerender(<Apps />);
  expect(guide()).toBeTruthy();
  mocks.accountID = 'account';
  mocks.query.mockReturnValue(result('VERIFIED'));
  rerender(<Apps />);
  expect(guide()).toBeNull();
});

it('opens the guide externally and remembers dismissal without recording preview events', () => {
  const send = vi.fn();
  vi.stubGlobal('inngest', { send });
  const { unmount } = render(<Apps previewComputeCard />);
  const link = screen.getByRole('link', { name: /view setup guide/i });
  expect(link.getAttribute('target')).toBe('_blank');
  expect(link.getAttribute('href')).toContain('/inngest-compute/quick-start');
  fireEvent.click(
    screen.getByRole('button', { name: 'Dismiss hosting suggestion' }),
  );
  unmount();
  render(<Apps previewComputeCard />);
  expect(screen.queryByRole('complementary')).toBeNull();
  expect(screen.getByText('Existing app')).toBeTruthy();
  expect(send).not.toHaveBeenCalled();
});

it.each([false, true])(
  'skips the card and eligibility check outside Production (preview %s)',
  (preview) => {
    mocks.slug = 'branch';
    render(<Apps previewComputeCard={preview} />);
    expect(guide()).toBeNull();
    expect(mocks.query.mock.lastCall?.[0].pause).toBe(true);
    expect(screen.getByText('Existing app')).toBeTruthy();
  },
);
