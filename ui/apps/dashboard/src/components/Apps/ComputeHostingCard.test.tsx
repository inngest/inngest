// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { Apps } from './Apps';

vi.mock('./useApps', () => ({
  useApps: () => ({ data: [{ id: 'existing' }] }),
}));
vi.mock('./AppCards', () => ({ default: () => <div>Existing app</div> }));
vi.mock('./useUnattachedSyncs', () => ({
  useLatestUnattachedSync: () => ({}),
}));
vi.mock('../Environments/environment-context', () => ({
  useEnvironment: () => ({ id: 'env', slug: 'production' }),
}));
vi.mock('@clerk/tanstack-react-start', () => ({
  useAuth: () => ({ userId: 'user', orgId: 'org' }),
  useOrganization: () => ({
    organization: { publicMetadata: { accountID: 'account' } },
  }),
  useUser: () => ({ user: { externalId: 'user' } }),
}));
const { enabled } = vi.hoisted(() => ({ enabled: { value: true } }));
vi.mock('./useComputeAccess', () => ({
  useComputeAccess: (check: boolean) =>
    check && enabled.value
      ? { accountID: 'account', status: 'VERIFIED' }
      : null,
}));

afterEach(() => {
  cleanup();
  localStorage.clear();
  enabled.value = true;
  vi.unstubAllGlobals();
});

it('hides the suggestion until the account inventory and rollout both allow it', () => {
  const { rerender } = render(<Apps />);
  const guide = () => screen.queryByRole('link', { name: /view setup guide/i });
  expect(guide()).toBeNull();
  rerender(
    <Apps
      computeInventory={{ accountID: 'account', hasComputeHostedApps: true }}
    />,
  );
  expect(guide()).toBeNull();
  rerender(
    <Apps
      computeInventory={{ accountID: 'different', hasComputeHostedApps: false }}
    />,
  );
  expect(guide()).toBeNull();
  const externalOnly = { accountID: 'account', hasComputeHostedApps: false };
  rerender(<Apps isArchived computeInventory={externalOnly} />);
  expect(guide()).toBeNull();
  enabled.value = false;
  rerender(<Apps computeInventory={externalOnly} />);
  expect(guide()).toBeNull();
  enabled.value = true;
  vi.stubGlobal(
    'IntersectionObserver',
    class {
      observe() {}
      disconnect() {}
    },
  );
  rerender(<Apps computeInventory={externalOnly} />);
  expect(guide()).toBeTruthy();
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
