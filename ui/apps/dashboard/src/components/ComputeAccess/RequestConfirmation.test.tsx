// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { RequestConfirmation } from './RequestConfirmation';
import { Route } from '@/routes/_authed/compute.request-confirmation';

const trackEvent = vi.fn();
vi.mock('@/utils/tracking', () => ({
  trackEvent: (event: unknown) => trackEvent(event),
  useTrackingUser: () => ({ account_id: 'current' }),
}));
vi.mock('@/components/Layout/TopBar', () => ({ default: () => null }));
vi.mock('@/components/Layout/BottomBar', () => ({ default: () => null }));
vi.mock('@/components/ComputeVerification/ComputeVerification', () => ({
  VerificationLayout: () => null,
}));

afterEach(() => {
  cleanup();
  vi.unstubAllEnvs();
  vi.clearAllMocks();
});

it('rejects production links and only allows the demo in preview or development', () => {
  const check = Route.options.beforeLoad!;
  vi.stubEnv('DEV', false);
  vi.stubEnv('VITE_VERCEL_ENV', 'production');
  expect(() => check({} as never)).toThrow();
  vi.stubEnv('VITE_VERCEL_ENV', 'preview');
  expect(() => check({} as never)).not.toThrow();
  vi.stubEnv('VITE_VERCEL_ENV', undefined);
  expect(() => check({} as never)).toThrow();
  vi.stubEnv('DEV', true);
  expect(() => check({} as never)).not.toThrow();
});

function clickLinks() {
  for (const link of screen.getAllByRole('link')) {
    link.addEventListener('click', (event) => event.preventDefault());
    fireEvent.click(link);
  }
}

it('shows the organization and both destinations without logging preview actions', () => {
  render(
    <RequestConfirmation
      request={{ kind: 'preview', accountName: 'Northstar Labs' }}
    />,
  );
  expect(
    screen.getByRole('heading', { name: 'You’re on the list' }),
  ).toBeTruthy();
  expect(screen.getByText(/Northstar Labs/)).toBeTruthy();
  expect(
    screen.getByRole('link', { name: 'Go to dashboard' }).getAttribute('href'),
  ).toBe('/');
  const guide = screen.getByRole('link', {
    name: 'Explore other hosting options',
  });
  expect(guide.getAttribute('target')).toBe('_blank');
  expect(guide.getAttribute('href')).toMatch(
    /^https:\/\/www\.inngest\.com\/docs\/durable-execution\/deploying-functions\/platforms\?/,
  );
  clickLinks();
  expect(trackEvent).not.toHaveBeenCalled();
});

it('only attributes clicks to the matching recorded account', () => {
  const { rerender } = render(
    <RequestConfirmation
      request={{ kind: 'recorded', accountID: 'other', accountName: 'Other' }}
    />,
  );
  clickLinks();
  expect(trackEvent).not.toHaveBeenCalled();
  rerender(
    <RequestConfirmation
      request={{
        kind: 'recorded',
        accountID: 'current',
        accountName: 'Current',
      }}
    />,
  );
  clickLinks();
  expect(trackEvent.mock.calls.map(([event]) => event.data)).toEqual(
    ['dashboard_clicked', 'hosting_options_clicked'].map((action) => ({
      account_id: 'current',
      surface: 'request_confirmation',
      action,
    })),
  );
});
