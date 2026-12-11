import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it, vi } from 'vitest';
import { ActionsMenu } from '@/components/Functions/ActionMenu';
import { Route as keys } from '@/routes/_authed/env/$envSlug/manage/$ingestKeys/route';
import { PermissionProvider, usePermissions } from './usePermissions';

const mocks = vi.hoisted(() => ({
  permissions: [] as string[],
  enabled: true,
  error: false,
  query: vi.fn(),
}));
vi.mock('@tanstack/react-router', () => ({
  createFileRoute: () => (opts: unknown) => opts,
  Outlet: () => null,
}));
vi.mock('@/components/FeatureFlags/hooks', () => ({
  useBooleanFlag: (key: string) => ({
    value: key === 'dashboard-rbac-ui' && mocks.enabled,
  }),
}));
vi.mock('urql', () => ({
  useQuery: (args: unknown) => {
    mocks.query(args);
    return [
      {
        data: { session: { permissions: mocks.permissions } },
        error: mocks.error,
      },
    ];
  },
}));
vi.mock('@/components/Manage/Keys', () => ({
  default: () => <span>keys list</span>,
}));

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
    const Keys = (keys as unknown as { component: () => React.ReactElement })
      .component;
    const html = renderToStaticMarkup(
      <PermissionProvider>
        <Access />
        <ActionsMenu
          showInvoke={vi.fn()}
          showReplay={vi.fn()}
          showPause={vi.fn()}
          showCancel={vi.fn()}
        />
        <Keys />
      </PermissionProvider>,
    );
    expect(html.includes('All actions')).toBe(write);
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
    const html = renderToStaticMarkup(
      <PermissionProvider>
        <Access admin={admin} />
        <ActionsMenu
          showInvoke={vi.fn()}
          showReplay={vi.fn()}
          showPause={vi.fn()}
          showCancel={vi.fn()}
        />
      </PermissionProvider>,
    );
    expect(mocks.query).toHaveBeenLastCalledWith(
      expect.objectContaining({ pause: true }),
    );
    expect(html.includes('billing')).toBe(admin);
    expect(html.includes('manage keys')).toBe(admin);
    expect(html).toContain('All actions');
  },
);
it('ignores stale grants on a failed permission check', () => {
  mocks.enabled = true;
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
