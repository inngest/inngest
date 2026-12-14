// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
  useRouter,
} from '@tanstack/react-router';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { Route as OrganizationListRoute } from '@/routes/(auth)/organization-list.$';
import { Route as DeviceRoute } from '@/routes/_authed/oauth/device';

const approvalUrl = '/oauth/device?request=cli-request&user_code=ABCD-EFGH';
let membershipCount: number | undefined;
let activeOrg: string;
const getToken = vi.fn(async () => activeOrg);

vi.mock('@clerk/tanstack-react-start', () => ({
  useOrganizationList: () => ({ userMemberships: { count: membershipCount } }),
  useAuth: () => ({
    isLoaded: true,
    userId: 'user',
    orgId: activeOrg,
    getToken,
  }),
  OrganizationList: ({
    afterSelectOrganizationUrl,
  }: {
    afterSelectOrganizationUrl: string;
  }) => {
    const router = useRouter();
    return (
      <button
        onClick={() => {
          activeOrg = 'Second org';
          void router.navigate({ href: afterSelectOrganizationUrl });
        }}
      >
        Second org
      </button>
    );
  },
}));
vi.mock('@/queries/environments', () => ({
  useEnvironments: () => [
    {
      data: [
        { id: activeOrg + '-prod', name: 'Production', type: 'PRODUCTION' },
      ],
    },
  ],
}));
vi.mock('@/components/Sandboxes/SandboxUpgradeNotice', () => ({
  SandboxUpgradeNotice: () => null,
}));

const fetchAuthorization = vi.fn(async (url: URL, init: RequestInit) => {
  if (init.method === 'POST') return Response.json({ status: 'approved' });
  expect(url.pathname + url.search).toBe(
    '/oauth/authorization?request=cli-request&user_code=ABCD-EFGH',
  );
  return Response.json({
    account_name: new Headers(init.headers)
      .get('Authorization')
      ?.slice('Bearer '.length),
    client_name: 'Inngest CLI',
    default_session_name: 'Inngest CLI',
    flow: 'device',
    permission_groups: [{ resource: 'apps', read: ['apps:read:*'], write: [] }],
    requested_scopes: ['apps:read:*'],
    user_code: 'ABCD-EFGH',
  });
});

beforeEach(() => {
  membershipCount = 2;
  activeOrg = 'First org';
  vi.stubEnv('VITE_API_URL', 'https://api.example.test');
  vi.stubGlobal('fetch', fetchAuthorization.mockClear());
  window.scrollTo = vi.fn();
});
afterEach(() => {
  cleanup();
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

function renderApproval(url = approvalUrl) {
  const root = createRootRoute({ component: Outlet });
  const device = createRoute({
    getParentRoute: () => root,
    path: '/oauth/device/',
    component: DeviceRoute.options.component,
    validateSearch: DeviceRoute.options.validateSearch,
  });
  const organizations = createRoute({
    getParentRoute: () => root,
    path: '/organization-list/$',
    component: OrganizationListRoute.options.component,
    validateSearch: OrganizationListRoute.options.validateSearch,
  });
  const router = createRouter({
    routeTree: root.addChildren([device, organizations]),
    history: createMemoryHistory({ initialEntries: [url] }),
  });
  render(<RouterProvider router={router} />);
  return router;
}

it('returns to the same request and approves it only when the user confirms in the selected organization', async () => {
  const router = renderApproval();
  await screen.findByText('First org');
  fireEvent.click(screen.getByRole('link', { name: 'Switch organization' }));
  const secondOrg = await screen.findByRole('button', { name: 'Second org' });
  expect(router.state.location.search).toEqual({ redirect_url: approvalUrl });
  fireEvent.click(secondOrg);
  await screen.findByText('Second org', { selector: 'strong' });
  expect(router.state.location.href).toBe(approvalUrl);
  expect(screen.getByText('ABCD-EFGH')).toBeTruthy();

  fireEvent.click(screen.getByText('Select an environment'));
  fireEvent.click(await screen.findByRole('option', { name: 'Production' }));
  const submissions = () =>
    fetchAuthorization.mock.calls.filter(([, init]) => init.method === 'POST');
  expect(submissions()).toHaveLength(0);

  fireEvent.click(screen.getByRole('button', { name: 'Approve' }));
  await screen.findByRole('heading', { name: 'Access approved' });
  expect(submissions()).toHaveLength(1);
  const [[url, init]] = submissions();
  expect(url.pathname).toBe('/oauth/authorization');
  expect(new Headers(init.headers).get('Authorization')).toBe(
    'Bearer Second org',
  );
  expect(JSON.parse(String(init.body))).toMatchObject({
    request: 'cli-request',
    permission_grants: ['apps:read:*'],
    resource_boundary_mode: 'single_env',
    workspace_id: 'Second org-prod',
  });
});

it.each([undefined, 0, 1])(
  'hides the switch with membership count %s',
  async (count) => {
    membershipCount = count;
    renderApproval();
    await screen.findByText('First org');
    expect(
      screen.queryByRole('link', { name: 'Switch organization' }),
    ).toBeNull();
  },
);

it('offers switching when the current organization has disabled CLI login', async () => {
  fetchAuthorization.mockResolvedValueOnce(
    Response.json({ error: 'CLI login disabled' }, { status: 403 }),
  );
  renderApproval();
  await screen.findByText('CLI login disabled');
  expect(
    screen.getByRole('link', { name: 'Switch organization' }),
  ).toBeTruthy();
});

it('keeps real device requests on the normal approval page even with a preview parameter', async () => {
  renderApproval(approvalUrl + '&preview=compute');
  await screen.findByText('First org');
  expect(screen.queryByText(/Preview only/)).toBeNull();
});
it('shows sample consent without loading a real request', async () => {
  renderApproval('/oauth/device?preview=compute');
  await screen.findByText(/Preview only/);
  expect(fetchAuthorization).not.toHaveBeenCalled();
});
