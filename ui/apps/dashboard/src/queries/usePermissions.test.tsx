import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it, vi } from 'vitest';
import { ActionsMenu } from '@/components/Functions/ActionMenu';
import { Route as keys } from '@/routes/_authed/env/$envSlug/manage/$ingestKeys/route';
import { usePermissions } from './usePermissions';

const mocks = vi.hoisted(() => ({ permissions: [] as string[] }));
vi.mock('@tanstack/react-router', () => ({
  getRouteApi: () => ({ useLoaderData: () => ({ profile: mocks }) }),
  createFileRoute: () => (opts: unknown) => opts,
  Outlet: () => null,
}));
vi.mock('@/components/Manage/Keys', () => ({
  default: () => <span>keys list</span>,
}));

function Access() {
  const can = usePermissions();
  return (
    <>
      {can('billing:write:manage') && 'billing'}
      {can('api_keys:write:manage') && 'manage keys'}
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
  it('uses the active profile for actions and key access', () => {
    mocks.permissions = permissions;
    const Keys = (keys as unknown as { component: () => React.ReactElement })
      .component;
    const html = renderToStaticMarkup(
      <>
        <Access />
        <ActionsMenu
          showInvoke={vi.fn()}
          showReplay={vi.fn()}
          showPause={vi.fn()}
          showCancel={vi.fn()}
        />
        <Keys />
      </>,
    );
    expect(html.includes('All actions')).toBe(write);
    expect(html.includes('keys list')).toBe(write);
    expect(html.includes('billing')).toBe(admin);
    expect(html.includes('manage keys')).toBe(admin);
  });
});
