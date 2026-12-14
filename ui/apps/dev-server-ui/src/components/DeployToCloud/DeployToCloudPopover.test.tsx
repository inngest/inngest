import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { DeployToCloudPopover } from './DeployToCloudPopover';

const trackEvent = vi.fn();
const writeText = vi.fn();
vi.mock('@/hooks/useTracking', () => ({ useTracking: () => ({ trackEvent }) }));

beforeEach(() => {
  const modals = document.createElement('div');
  modals.id = 'modals';
  document.body.appendChild(modals);
  vi.stubGlobal(
    'IntersectionObserver',
    class {
      constructor(private callback: IntersectionObserverCallback) {}
      observe() {
        this.callback(
          [{ isIntersecting: true } as IntersectionObserverEntry],
          this as unknown as IntersectionObserver,
        );
      }
      disconnect() {}
    },
  );
  Object.defineProperty(navigator, 'clipboard', {
    configurable: true,
    value: { writeText },
  });
  writeText.mockResolvedValue(undefined);
  render(<DeployToCloudPopover />);
  fireEvent.click(screen.getByRole('button', { name: 'Move to cloud' }));
});
afterEach(() => {
  cleanup();
  document.getElementById('modals')?.remove();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  Reflect.deleteProperty(navigator, 'clipboard');
});

it('shows both commands and tracks successful copies and external links', async () => {
  expect(
    screen.getByText('Compute is available to select accounts.'),
  ).toBeTruthy();
  expect(screen.getByText(/New to Inngest Cloud/)).toBeTruthy();
  for (const command of ['login', 'deploy']) {
    fireEvent.click(
      screen.getByRole('button', { name: `Copy ${command} command` }),
    );
    await waitFor(() =>
      expect(trackEvent).toHaveBeenCalledWith(
        'cli/dev_ui.deploy_to_cloud.action',
        { surface: 'dev_server', action: `${command}_copied` },
      ),
    );
  }
  expect(writeText.mock.calls.flat()).toEqual([
    'npx inngest-cli@latest login --force',
    'npx inngest-cli@latest deploy',
  ]);
  const links = screen.getAllByRole('link');
  expect(
    links.map((link) => new URL(link.getAttribute('href')!).pathname),
  ).toEqual([
    '/sign-up',
    '/docs/durable-execution/deploying-functions/inngest-compute/quick-start',
    '/docs/durable-execution/deploying-functions/platforms',
  ]);
  for (const link of links) {
    expect(link.getAttribute('target')).toBe('_blank');
    link.addEventListener('click', (e) => e.preventDefault());
    fireEvent.click(link);
  }
  expect(trackEvent.mock.calls.map(([, data]) => data.action)).toEqual([
    'viewed',
    'opened',
    'login_copied',
    'deploy_copied',
    'signup_clicked',
    'setup_guide_clicked',
    'hosting_options_clicked',
  ]);
});

it('keeps the command available when clipboard access fails', async () => {
  writeText.mockRejectedValueOnce(new Error('Denied'));
  fireEvent.click(screen.getByRole('button', { name: 'Copy deploy command' }));
  expect(await screen.findByRole('alert')).toBeTruthy();
  expect(screen.getByText('npx inngest-cli@latest deploy')).toBeTruthy();
  expect(trackEvent).toHaveBeenCalledTimes(2);
});
