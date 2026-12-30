// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import type { PropsWithChildren } from 'react';
import { ComputeAppsEmptyState } from './ComputeAppsEmptyState';
import { trackingReadyEvent } from '@/utils/tracking';

const navigate = vi.hoisted(() => vi.fn());
vi.mock('@tanstack/react-router', () => ({
  Link: ({
    children,
    to,
    onClick,
  }: PropsWithChildren<{ to: string; onClick: () => void }>) => (
    <a
      href={to}
      onClick={(event) => {
        event.preventDefault();
        onClick();
      }}
    >
      {children}
    </a>
  ),
  useNavigate: () => navigate,
}));
vi.mock('@clerk/tanstack-react-start', () => ({
  useUser: () => ({ user: { externalId: 'user' } }),
  useOrganization: () => ({
    organization: { publicMetadata: { accountID: 'acct' } },
  }),
}));
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

it('records a visible impression once and distinguishes actions from deployment outcomes', () => {
  const send = vi.fn();
  const copy = vi.fn().mockResolvedValue(undefined);
  Object.defineProperty(navigator, 'clipboard', {
    configurable: true,
    value: { writeText: copy },
  });
  let intersect: (entries: { isIntersecting: boolean }[]) => void = () => {};
  vi.stubGlobal(
    'IntersectionObserver',
    class {
      constructor(callback: typeof intersect) {
        intersect = callback;
      }
      observe() {}
      disconnect() {}
    },
  );
  render(
    <ComputeAppsEmptyState
      tracking={{ accountID: 'acct', status: 'REQUIRED' }}
      envSlug="production"
    />,
  );
  intersect([{ isIntersecting: true }]);
  vi.stubGlobal('inngest', { send });
  window.dispatchEvent(new Event(trackingReadyEvent));
  intersect([{ isIntersecting: true }]);
  expect(screen.getByText(/An app is a group/).closest('a')).toBeNull();
  const buttons = screen.getAllByRole('button', { name: 'Copy' });
  expect(buttons).toHaveLength(1);
  expect(buttons[0].querySelector('svg')).toBeTruthy();
  expect(screen.getByText('View deployment guide')).toBeTruthy();
  expect(screen.getByText('View docs')).toBeTruthy();
  fireEvent.click(buttons[0]);
  fireEvent.click(screen.getByRole('button', { name: 'Sync app' }));
  expect(copy.mock.calls.flat()).toEqual(['npx inngest-cli@latest deploy']);
  expect(navigate).toHaveBeenCalledWith({
    to: '/env/production/apps/sync-new',
    search: { entry: 'external_host', preview: undefined },
  });
  const events = send.mock.calls.map(([event]) => event);
  expect(
    events.filter((event) => event.name === 'app/compute.discovery.viewed'),
  ).toHaveLength(1);
  expect(
    events
      .filter((event) => event.name === 'app/compute.discovery.action')
      .map((event) => event.data.action),
  ).toEqual(['deploy_copy_clicked', 'sync_button_clicked']);
  expect(
    events.every(
      (event) =>
        event.user.account_id === 'acct' &&
        event.data.account_id === 'acct' &&
        event.data.surface === 'apps_empty',
    ),
  ).toBe(true);
});

it('allows UI review without sending discovery events', () => {
  const send = vi.fn();
  vi.stubGlobal('inngest', { send });
  render(<ComputeAppsEmptyState envSlug="production" />);
  fireEvent.click(screen.getByRole('button', { name: 'Sync app' }));
  expect(navigate).toHaveBeenCalled();
  expect(send).not.toHaveBeenCalled();
});

it.each([
  ['REQUIRED', '/verify?account_id=acct&source=dashboard'],
  ['VERIFIED', null],
] as const)(
  'links a %s account to verification before the deploy command',
  (status, href) => {
    vi.stubGlobal(
      'IntersectionObserver',
      class {
        observe() {}
        disconnect() {}
      },
    );
    render(
      <ComputeAppsEmptyState
        tracking={{ accountID: 'acct', status }}
        envSlug="production"
      />,
    );
    const verify = screen.queryByRole('link', { name: 'Verify account' });
    expect(verify?.getAttribute('href') ?? null).toBe(href);
    expect(screen.getByRole('button', { name: 'Copy' })).toBeTruthy();
  },
);
