// @vitest-environment jsdom
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from '@testing-library/react';
import { renderToStaticMarkup } from 'react-dom/server';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ActionsMenu } from '@/components/Functions/ActionMenu';
import { PageAccess } from '@/components/Layout/PageAccess';
import {
  PermissionProvider,
  useCanQuery,
  usePermissions,
} from './usePermissions';

const mocks = vi.hoisted(() => ({
  permissions: [] as string[] | null,
  enabled: true,
  ready: true,
  loading: false,
  routeId: '/_authed/env/$envSlug/manage/$ingestKeys',
  error: false as boolean | object,
  refresh: vi.fn(),
  query: vi.fn(),
}));
vi.mock('@tanstack/react-router', () => ({
  Link: ({ children }: { children: string }) => <a>{children}</a>,
  useParams: () => ({ envSlug: 'production' }),
  useRouter: () => ({ history: { canGoBack: () => true } }),
  useMatches: ({
    select,
  }: {
    select: (matches: { routeId: string }[]) => unknown;
  }) => select([{ routeId: mocks.routeId }]),
}));
vi.mock('@/components/FeatureFlags/hooks', () => ({
  useBooleanFlag: (key: string) => ({
    value: key === 'dashboard-rbac' && mocks.enabled,
    isReady: mocks.ready,
  }),
}));
vi.mock('urql', () => ({
  useQuery: (args: unknown) => {
    mocks.query(args);
    return [
      {
        fetching: mocks.loading,
        data: mocks.loading
          ? undefined
          : {
              session: mocks.permissions && { permissions: mocks.permissions },
            },
        error: mocks.error,
      },
      mocks.refresh,
    ];
  },
}));

beforeEach(() => {
  mocks.enabled = true;
  mocks.ready = true;
  mocks.refresh.mockClear();
  mocks.routeId = '/_authed/env/$envSlug/manage/$ingestKeys';
  mocks.loading = false;
  mocks.error = false;
  mocks.permissions = [];
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

function Access({ admin = false }: { admin?: boolean }) {
  const can = usePermissions();
  return (
    <>
      {can('billing:write:manage', admin) && 'billing'}
      {can('api_keys:write:manage', admin) && 'manage keys'}
    </>
  );
}

describe.each([
  {
    name: 'Viewer',
    permissions: ['functions:read:list'],
    write: false,
    admin: false,
  },
  {
    name: 'Member',
    permissions: ['functions:write:invoke', 'event_keys:read:list'],
    write: true,
    admin: false,
  },
  {
    name: 'Admin',
    permissions: [
      'functions:write:invoke',
      'event_keys:read:list',
      'billing:write:manage',
      'api_keys:write:manage',
    ],
    write: true,
    admin: true,
  },
])('$name', ({ permissions, write, admin }) => {
  it('uses session permissions for actions and key access', () => {
    mocks.permissions = permissions;
    const html = render(
      <PermissionProvider>
        <Access />
        <ActionsMenu
          showInvoke={vi.fn()}
          showReplay={vi.fn()}
          showPause={vi.fn()}
          showCancel={vi.fn()}
        />
        <PageAccess>keys list</PageAccess>
      </PermissionProvider>,
    ).container.innerHTML;
    expect(html).toContain('All actions');
    expect(html.includes('keys list')).toBe(write);
    expect(html.includes('billing')).toBe(admin);
    expect(html.includes('manage keys')).toBe(admin);
  });
});

it.each([false, true])(
  'keeps existing checks and skips the query when disabled (admin=%s)',
  (admin) => {
    mocks.enabled = false;
    mocks.permissions = admin ? [] : ['billing:write:manage'];
    const html = render(
      <PermissionProvider>
        <Access admin={admin} />
        <PageAccess>keys list</PageAccess>
        <ActionsMenu
          showInvoke={vi.fn()}
          showReplay={vi.fn()}
          showPause={vi.fn()}
          showCancel={vi.fn()}
        />
      </PermissionProvider>,
    ).container.innerHTML;
    expect(mocks.query).toHaveBeenLastCalledWith(
      expect.objectContaining({ pause: true }),
    );
    expect(html.includes('billing')).toBe(admin);
    expect(html.includes('manage keys')).toBe(admin);
    expect(html).toContain('All actions');
    expect(html).toContain('keys list');
  },
);
it('waits for the flag and all required grants before optional reads', () => {
  function Probe() {
    return useCanQuery('billing:read:get', 'accounts:read:get')
      ? 'load'
      : 'skip';
  }
  const read = () =>
    renderToStaticMarkup(
      <PermissionProvider>
        <Probe />
      </PermissionProvider>,
    );
  mocks.ready = false;
  mocks.enabled = false;
  expect(read()).toBe('skip');
  mocks.ready = true;
  expect(read()).toBe('load');
  mocks.enabled = true;
  mocks.loading = true;
  expect(read()).toBe('skip');
  mocks.loading = false;
  mocks.permissions = ['billing:read:get'];
  expect(read()).toBe('skip');
  mocks.permissions.push('accounts:read:get');
  expect(read()).toBe('load');
});

it('renders navigation while the flag loads without exposing pages or actions', () => {
  mocks.ready = false;
  mocks.enabled = false;
  const html = renderToStaticMarkup(
    <PermissionProvider>
      <nav>Navigation</nav>
      <Access admin />
      <PageAccess>keys list</PageAccess>
    </PermissionProvider>,
  );
  expect(html).toContain('<nav>Navigation</nav>');
  expect(html).toContain('aria-label="Loading"');
  expect(html).not.toContain('keys list');
  expect(html).not.toContain('manage keys');
});

it('ignores stale grants on a failed permission check', () => {
  mocks.error = true;
  mocks.permissions = ['billing:write:manage'];
  const html = renderToStaticMarkup(
    <PermissionProvider>
      <Access admin />
    </PermissionProvider>,
  );
  expect(mocks.query).toHaveBeenLastCalledWith(
    expect.objectContaining({ pause: false }),
  );
  expect(html).toBe('');
});

it('keeps navigation available and distinguishes denial from a failed lookup', () => {
  mocks.routeId = '/_authed/env/$envSlug/runs/';
  mocks.permissions = ['runs:read:list'];
  mocks.loading = true;
  const render = () =>
    renderToStaticMarkup(
      <PermissionProvider>
        <nav>Runs</nav>
        <PageAccess>run list</PageAccess>
      </PermissionProvider>,
    );

  expect(render()).toContain('aria-label="Loading"');
  mocks.loading = false;
  expect(render()).toContain('run list');
  mocks.error = true;
  expect(render()).toContain('Couldn’t check your access');
  mocks.error = false;
  mocks.permissions = [];
  const denied = render();
  expect(denied).toContain('<nav>Runs</nav>');
  expect(denied).toContain('Ask an organization admin');
  expect(denied).not.toContain('run list');
});

function KeysPage() {
  return (
    <PermissionProvider>
      <Access admin />
      <PageAccess>keys list</PageAccess>
    </PermissionProvider>
  );
}

it('stops a stuck check without exposing the page or granting actions', () => {
  vi.useFakeTimers();
  mocks.loading = true;
  const { rerender } = render(<KeysPage />);
  expect(screen.getByRole('status', { name: 'Loading' })).toBeTruthy();
  expect(screen.queryByText('keys list')).toBeNull();
  act(() => {
    vi.advanceTimersByTime(10_000);
  });
  expect(screen.queryByRole('status')).toBeNull();
  expect(screen.getByRole('button', { name: 'Reload page' })).toBeTruthy();
  expect(mocks.query).toHaveBeenLastCalledWith(
    expect.objectContaining({ pause: true }),
  );
  expect(screen.queryByText(/billing/)).toBeNull();
  expect(screen.queryByText('keys list')).toBeNull();

  mocks.enabled = false;
  rerender(<KeysPage />);
  expect(screen.getByText(/keys list/)).toBeTruthy();
});

it('retries a timed out check on focus and uses the new grants', () => {
  vi.useFakeTimers();
  mocks.loading = true;
  const { rerender } = render(<KeysPage />);
  act(() => {
    vi.advanceTimersByTime(10_000);
  });
  act(() => {
    window.dispatchEvent(new Event('focus'));
  });
  expect(mocks.query).toHaveBeenLastCalledWith(
    expect.objectContaining({ pause: false }),
  );
  mocks.loading = false;
  mocks.permissions = ['event_keys:read:list'];
  rerender(<KeysPage />);
  expect(screen.getByText('keys list')).toBeTruthy();
});

it.each([undefined, 429, 503])(
  'keeps reads and disables writes on transient refetch failure (%s)',
  (status) => {
    mocks.permissions = ['event_keys:read:list', 'billing:write:manage'];
    const { rerender } = render(<KeysPage />);
    expect(screen.getByText(/billing/)).toBeTruthy();
    act(() => {
      window.dispatchEvent(new Event('focus'));
    });
    expect(mocks.refresh).toHaveBeenCalledOnce();
    mocks.error = {
      networkError: new Error('temporary failure'),
      response: status ? { status } : undefined,
      graphQLErrors: [],
    };
    mocks.permissions = null;
    rerender(<KeysPage />);
    expect(screen.getByText('keys list')).toBeTruthy();
    expect(screen.getByRole('status').textContent).toContain(
      'Changes are disabled',
    );
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(mocks.refresh).toHaveBeenCalledWith({
      requestPolicy: 'network-only',
    });
    expect(screen.queryByText(/billing/)).toBeNull();
    mocks.error = false;
    mocks.permissions = [];
    rerender(<KeysPage />);
    expect(screen.queryByText('keys list')).toBeNull();
    expect(screen.getByRole('alert').textContent).toContain('admin');
  },
);

it('discards prior access on authentication failure', () => {
  mocks.permissions = ['event_keys:read:list'];
  const { rerender } = render(<KeysPage />);
  mocks.error = {
    networkError: new Error('unauthorized'),
    response: { status: 401 },
    graphQLErrors: [],
  };
  rerender(<KeysPage />);
  expect(screen.queryByText('keys list')).toBeNull();
  mocks.error = { networkError: new Error('offline'), graphQLErrors: [] };
  rerender(<KeysPage />);
  expect(screen.queryByText('keys list')).toBeNull();
});

it('clears the timeout when permissions arrive', () => {
  vi.useFakeTimers();
  mocks.loading = true;
  const { rerender } = render(<KeysPage />);
  mocks.loading = false;
  mocks.permissions = ['event_keys:read:list'];
  rerender(<KeysPage />);
  act(() => {
    vi.advanceTimersByTime(10_000);
  });
  expect(screen.getByText('keys list')).toBeTruthy();
});

it('treats a missing session as a failed check, not a role denial', () => {
  mocks.permissions = null;
  render(<KeysPage />);
  expect(screen.getByRole('alert').textContent).toContain(
    'Couldn’t check your access',
  );
  expect(screen.queryByText('keys list')).toBeNull();
});

it('requires app sync access before rendering unattached syncs', () => {
  mocks.routeId = '/_authed/env/$envSlug/unattached-syncs/';
  mocks.permissions = ['functions:read:list'];
  const { rerender } = render(<KeysPage />);
  expect(screen.getByRole('alert').textContent).toContain('don’t have access');
  mocks.permissions = ['apps:read:list_syncs'];
  rerender(<KeysPage />);
  expect(screen.getByText('keys list')).toBeTruthy();
});

it.each([
  ['/_authed/env/$envSlug/apps/$externalID/syncs/', 'apps:read:list_syncs'],
  [
    '/_authed/env/$envSlug/event-types/$eventTypeName/events/',
    'events:read:list',
  ],
  [
    '/_authed/env/$envSlug/sessions/$sessionKey/$sessionId/',
    'sessions:read:list',
  ],
  ['/_authed/integrations/vercel/callback/', 'integrations:read:get'],
])('checks direct access to %s', (routeId, permission) => {
  mocks.routeId = routeId;
  const { rerender } = render(<KeysPage />);
  expect(screen.getByRole('alert').textContent).toContain('don’t have access');
  mocks.permissions = [permission];
  rerender(<KeysPage />);
  expect(screen.getByText('keys list')).toBeTruthy();
});

it('allows metrics readers to open Overview without granting billing access', () => {
  mocks.permissions = ['metrics:read:get'];
  const render = (routeId: string) => {
    mocks.routeId = routeId;
    return renderToStaticMarkup(
      <PermissionProvider>
        <PageAccess>page content</PageAccess>
      </PermissionProvider>,
    );
  };
  expect(render('/_authed/env/$envSlug/')).toContain('page content');
  expect(render('/_authed/billing')).not.toContain('page content');
  mocks.permissions = ['events:read:list'];
  expect(render('/_authed/env/$envSlug/')).toContain('Events');
  expect(
    render('/_authed/env/$envSlug/functions/$slug/replays/'),
  ).not.toContain('page content');
  expect(render('/_authed/settings/integrations/vercel/')).not.toContain(
    'page content',
  );
  mocks.permissions = [];
  expect(render('/_authed/env/$envSlug/')).not.toContain('page content');
});

it('refreshes once for concurrent permission denials', () => {
  render(<KeysPage />);
  act(() => {
    window.dispatchEvent(new Event('inngest:permission-denied'));
    window.dispatchEvent(new Event('inngest:permission-denied'));
  });
  expect(mocks.refresh).toHaveBeenCalledOnce();
});
