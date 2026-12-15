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

it('says Compute is available to select accounts', () => {
  expect(
    screen.getByText(
      /^Compute is available to select accounts\. Open your app folder and start Docker\./,
    ),
  ).toBeTruthy();
});

it('shows only deploy and tracks successful copies and external links', async () => {
  expect(
    screen.getByRole('dialog', { name: 'Deploy to Inngest Compute' }),
  ).toBeTruthy();
  expect(screen.queryByText(/inngest-cli@latest login/)).toBeNull();
  expect(
    screen.getByText(
      /Your app will appear in Apps on Inngest Cloud\. New to Inngest Cloud\?/,
    ),
  ).toBeTruthy();
  expect(
    screen
      .getByRole('link', { name: 'Set up your Dockerfile and inngest.toml' })
      .getAttribute('href'),
  ).toContain('ref=dev-server-move-to-cloud#1-create-an-app');
  fireEvent.click(screen.getByRole('button', { name: 'Copy deploy command' }));
  await waitFor(() =>
    expect(trackEvent).toHaveBeenCalledWith(
      'cli/dev_ui.deploy_to_cloud.action',
      { surface: 'dev_server', action: 'deploy_copied' },
    ),
  );
  expect(writeText.mock.calls.flat()).toEqual([
    'npx inngest-cli@latest deploy',
  ]);
  const links = screen.getAllByRole('link');
  expect(
    links.map((link) => new URL(link.getAttribute('href')!).pathname),
  ).toEqual([
    '/docs/durable-execution/deploying-functions/inngest-compute/quick-start',
    '/sign-up',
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
    'deploy_copied',
    'setup_guide_clicked',
    'signup_clicked',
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
