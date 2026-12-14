// @vitest-environment jsdom
import {
  waitFor,
  cleanup,
  fireEvent,
  render,
  screen,
} from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import DeployApp from './DeployApp';
const mocks = vi.hoisted(() => ({
  access: vi.fn(),
  navigate: vi.fn(),
  complete: vi.fn(),
  send: vi.fn(),
}));
vi.mock('@tanstack/react-router', async (original) => ({
  ...(await original<typeof import('@tanstack/react-router')>()),
  useNavigate: () => mocks.navigate,
}));
vi.mock('@clerk/tanstack-react-start', () => ({
  useUser: () => ({ user: { externalId: 'developer' } }),
  useOrganization: () => ({
    organization: { id: 'org', publicMetadata: { accountID: 'acct' } },
  }),
}));
vi.mock('urql', () => ({ useQuery: mocks.access }));
vi.mock('./useOnboardingStep', () => ({
  default: () => ({ updateCompletedSteps: mocks.complete }),
}));
vi.mock('./useOnboardingTracking', () => ({
  useOnboardingTracking: () => null,
}));
vi.mock('../Environments/environment-context', () => ({
  useEnvironment: () => ({ id: 'env' }),
}));
vi.mock('@/queries/useSetupKey', () => ({
  useSetupKey: () => ({ key: 'test-key' }),
}));
vi.mock('@/queries/useDefaultEventKey', () => ({
  useDefaultEventKey: () => ({}),
}));
vi.mock('@/queries/useVercelIntegration', () => ({
  useVercelIntegration: () => ({}),
}));
vi.mock('@/components/Secret', () => ({ Secret: () => null }));
function eligible() {
  mocks.access.mockReturnValue([
    {
      data: {
        account: { id: 'acct', computeVerification: { status: 'REQUIRED' } },
      },
    },
  ]);
}
beforeEach(() => {
  eligible();
  vi.stubGlobal('inngest', { send: mocks.send });
  vi.stubGlobal(
    'IntersectionObserver',
    class {
      constructor(private cb: IntersectionObserverCallback) {}
      observe() {
        this.cb(
          [{ isIntersecting: true } as IntersectionObserverEntry],
          this as unknown as IntersectionObserver,
        );
      }
      disconnect() {}
    },
  );
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});
it('shows Compute first, records exposure, and goes directly to manual sync', () => {
  render(<DeployApp envSlug="production" preview={false} />);
  expect(
    screen.getAllByRole('tab').map((tab) => tab.textContent?.trim()),
  ).toEqual([
    'Inngest Compute',
    'Vercel',
    'Cloudflare',
    'Fly.io',
    'Other providers',
  ]);
  expect(screen.getByRole('tab', { selected: true }).textContent).toContain(
    'Inngest Compute',
  );
  expect(screen.getAllByRole('button', { name: 'Copy' })).toHaveLength(2);
  expect(mocks.send.mock.calls[0][0]).toMatchObject({
    name: 'app/compute.discovery.viewed',
    data: {
      account_id: 'acct',
      surface: 'cloud_onboarding',
      provider: 'compute',
    },
  });
  fireEvent.click(screen.getByRole('button', { name: 'Go to sync' }));
  expect(mocks.navigate).toHaveBeenCalledWith({
    to: '/env/production/onboarding/sync-app',
    search: { nonVercel: 'true' },
  });
  expect(mocks.complete.mock.calls.map(([step]) => step)).toEqual([
    'deploy-app',
  ]);
  expect(mocks.send.mock.lastCall?.[0].data.action).toBe('go_to_sync_clicked');
});
it('preserves a provider choice made before eligibility resolves', () => {
  mocks.access.mockReturnValue([{ fetching: true }]);
  const view = render(<DeployApp envSlug="production" preview={false} />);
  expect(screen.queryByRole('button', { name: 'Go to sync' })).toBeNull();
  expect(screen.getByRole('tab', { selected: true }).textContent).toContain(
    'Vercel',
  );
  fireEvent.mouseDown(screen.getByRole('tab', { name: 'Cloudflare' }), {
    button: 0,
  });
  eligible();
  view.rerender(<DeployApp envSlug="production" preview={false} />);
  expect(screen.getByRole('tab', { selected: true }).textContent).toContain(
    'Cloudflare',
  );
  fireEvent.mouseDown(screen.getByRole('tab', { name: 'Inngest Compute' }), {
    button: 0,
  });
  expect(mocks.send.mock.lastCall?.[0].data).toMatchObject({
    action: 'provider_selected',
    provider: 'compute',
    previous_provider: 'cloudflare',
  });
});
it('lets reviewers follow the shortcut without recording exposure or completion', () => {
  render(<DeployApp envSlug="production" preview />);
  fireEvent.click(screen.getByRole('button', { name: 'Go to sync' }));
  expect(mocks.navigate).toHaveBeenCalled();
  expect(mocks.complete).not.toHaveBeenCalled();
  expect(mocks.send).not.toHaveBeenCalled();
});

it('reaches Other providers by keyboard after Fly.io', async () => {
  render(<DeployApp envSlug="production" preview />);
  const fly = screen.getByRole('tab', { name: 'Fly.io' });
  fireEvent.mouseDown(fly, { button: 0 });
  fly.focus();
  fireEvent.keyDown(fly, { key: 'ArrowRight' });
  await waitFor(() =>
    expect(screen.getByRole('tab', { selected: true }).textContent).toContain(
      'Other providers',
    ),
  );
});
