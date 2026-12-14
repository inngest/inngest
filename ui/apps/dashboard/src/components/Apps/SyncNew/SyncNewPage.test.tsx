// @vitest-environment jsdom
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { Route } from '@/routes/_authed/env/$envSlug/apps/sync-new/index';

const state = vi.hoisted(() => ({
  access: vi.fn(),
  account: 'acct',
  envSlug: 'production',
  search: {} as { entry?: 'external_host'; preview?: 'compute' },
  send: vi.fn(),
}));
vi.mock('@tanstack/react-router', async (original) => ({
  ...(await original<typeof import('@tanstack/react-router')>()),
  createFileRoute: () => (options: object) => ({
    options,
    useParams: () => ({ envSlug: state.envSlug }),
    useSearch: () => state.search,
  }),
  useNavigate: () => vi.fn(),
  Link: ({ children }: React.PropsWithChildren) => <a>{children}</a>,
}));
vi.mock('@clerk/tanstack-react-start', () => ({
  useUser: () => ({ user: { externalId: 'user' } }),
  useOrganization: () => ({
    organization: {
      id: state.account,
      publicMetadata: { accountID: state.account },
    },
  }),
}));
vi.mock('urql', () => ({ useQuery: state.access }));
vi.mock('./ManualSync', () => ({
  ManualSync: ({ showCompute }: { showCompute: boolean }) => (
    <input data-compute={showCompute} aria-label="App URL" />
  ),
}));
const Page = Route.options.component!;
function eligible() {
  state.access.mockReturnValue([
    {
      data: {
        account: {
          id: state.account,
          computeVerification: { status: 'REQUIRED' },
        },
      },
    },
  ]);
}
beforeEach(() => {
  state.account = 'acct';
  state.envSlug = 'production';
  state.search = {};
  eligible();
  vi.stubGlobal('inngest', { send: state.send });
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
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});
it('shows four methods in order and records the default only as a view', () => {
  render(<Page />);
  expect(
    screen.getAllByRole('tab').map((tab) => tab.textContent?.trim()),
  ).toEqual([
    'Sync manually',
    'Inngest Compute',
    'Sync with Vercel',
    'Curl command',
  ]);
  expect(screen.getByRole('tab', { selected: true }).textContent?.trim()).toBe(
    'Sync manually',
  );
  expect(
    state.send.mock.calls.map(([event]) => [event.name, event.data]),
  ).toEqual([
    [
      'app/compute.discovery.viewed',
      expect.objectContaining({
        account_id: 'acct',
        surface: 'sync_new',
        entry_source: 'general',
        method: 'manual',
      }),
    ],
  ]);
  fireEvent.mouseDown(screen.getByRole('tab', { name: 'Sync with Vercel' }), {
    button: 0,
  });
  expect(state.send.mock.lastCall?.[0].data).toMatchObject({
    action: 'method_selected',
    method: 'vercel',
    previous_method: 'manual',
  });
});
it('opens the manual form from external hosting and allows keyboard method selection', async () => {
  state.search = { entry: 'external_host' };
  render(<Page />);
  const manual = screen.getByRole('tab', { selected: true });
  expect(manual.textContent?.trim()).toBe('Sync manually');
  act(() => manual.focus());
  fireEvent.keyDown(manual, { key: 'ArrowRight' });
  await waitFor(() =>
    expect(
      screen.getByRole('tab', { selected: true }).textContent?.trim(),
    ).toBe('Inngest Compute'),
  );
  expect(state.send.mock.lastCall?.[0].data.entry_source).toBe('external_host');
});
it('preserves a manual form in use when access arrives and resets on account switch', () => {
  state.access.mockReturnValue([{ fetching: true }]);
  const view = render(<Page />);
  fireEvent.focus(screen.getByLabelText('App URL'));
  eligible();
  view.rerender(<Page />);
  expect(screen.getByRole('tab', { selected: true }).textContent?.trim()).toBe(
    'Sync manually',
  );
  fireEvent.mouseDown(screen.getByRole('tab', { name: 'Inngest Compute' }), {
    button: 0,
  });
  state.account = 'second';
  eligible();
  view.rerender(<Page />);
  expect(screen.getByRole('tab', { selected: true }).textContent?.trim()).toBe(
    'Sync manually',
  );
});
it('shows the Production preview without collecting discovery events', () => {
  state.search = { preview: 'compute' };
  const view = render(<Page />);
  expect(screen.getByRole('tab', { selected: true }).textContent?.trim()).toBe(
    'Sync manually',
  );
  fireEvent.mouseDown(screen.getByRole('tab', { name: 'Curl command' }), {
    button: 0,
  });
  expect(state.send).not.toHaveBeenCalled();
  state.envSlug = 'branch';
  view.rerender(<Page />);
  expect(screen.queryByRole('tab', { name: 'Inngest Compute' })).toBeNull();
});

it.each([
  { fetching: true },
  { error: true },
  {
    data: {
      account: { id: 'acct', computeVerification: { status: 'NOT_ELIGIBLE' } },
    },
  },
])('keeps the original Sync screen without confirmed access', (access) => {
  state.access.mockReturnValue([access]);
  render(<Page />);
  expect(screen.getAllByRole('tab')).toHaveLength(3);
  expect(screen.getByText(/Since your code is hosted/)).toBeTruthy();
  expect(screen.getByLabelText('App URL').dataset.compute).toBe('false');
  expect(
    screen
      .getByRole('tab', { name: 'Sync manually' })
      .classList.contains('w-36'),
  ).toBe(true);
  fireEvent.mouseDown(screen.getByRole('tab', { name: 'Sync with Vercel' }), {
    button: 0,
  });
  expect(screen.getByText(/Inngest enables you to host/)).toBeTruthy();
  expect(state.send).not.toHaveBeenCalled();
});
