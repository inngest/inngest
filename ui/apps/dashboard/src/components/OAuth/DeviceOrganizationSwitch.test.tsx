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
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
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

let permissionGroups: { resource: string; read: string[]; write: string[] }[];
const fetchAuthorization = vi.fn(async (url: URL, init: RequestInit) => {
  if (url.pathname === '/oauth/device/authorization/resolve')
    return Response.json({ request: 'cli-request', user_code: 'ABCD-EFGH' });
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
    permission_groups: permissionGroups,
    requested_scopes: permissionGroups.flatMap((g) => [...g.read, ...g.write]),
    user_code: 'ABCD-EFGH',
  });
});

beforeEach(() => {
  permissionGroups = [{ resource: 'apps', read: ['apps:read:*'], write: [] }];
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

it('lets the user switch or cancel when their role grants no requested permissions', async () => {
  permissionGroups = [];
  renderApproval();
  await screen.findByText(/doesn’t include any of the permissions/);
  expect(screen.queryByRole('button', { name: 'Approve' })).toBeNull();
  expect(
    screen.getByRole('link', { name: 'Switch organization' }),
  ).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
  await screen.findByRole('heading', { name: 'Access denied' });
  expect(fetchAuthorization).toHaveBeenLastCalledWith(
    expect.objectContaining({ pathname: '/oauth/authorization/deny' }),
    expect.objectContaining({ method: 'POST' }),
  );
});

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

describe('logins from inngest deploy', () => {
  const computeUrl = approvalUrl + '&intent=compute';
  const submissions = () =>
    fetchAuthorization.mock.calls.filter(
      ([url, init]) =>
        init.method === 'POST' && url.pathname === '/oauth/authorization',
    );
  beforeEach(() => {
    // the CLI asks for more than a deploy needs
    permissionGroups = [
      { resource: 'apps', read: ['apps:read:*'], write: ['apps:write:*'] },
      {
        resource: 'images',
        read: ['images:read:*'],
        write: ['images:write:*'],
      },
      { resource: 'runs', read: ['runs:read:*'], write: [] },
    ];
  });

  it('approves everything the CLI asked for, for Production, in one click', async () => {
    renderApproval(computeUrl);
    await screen.findByRole('heading', { name: 'Inngest Compute' });
    expect(
      screen.getByText(
        'The CLI can manage builds and deployments, along with other resources such as runs and events. Customize permissions to review or change what the CLI can access.',
        { selector: 'p' },
      ),
    ).toBeTruthy();
    expect(screen.getByText('ABCD-EFGH')).toBeTruthy();
    expect(screen.getByText('Production')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Approve access' }));
    await screen.findByRole('heading', { name: 'Inngest CLI connected' });
    expect(submissions()).toHaveLength(1);
    expect(JSON.parse(String(submissions()[0][1].body))).toMatchObject({
      request: 'cli-request',
      permission_grants: [
        'apps:read:*',
        'apps:write:*',
        'images:read:*',
        'images:write:*',
        'runs:read:*',
      ],
      resource_boundary_mode: 'single_env',
      workspace_id: 'First org-prod',
    });
  });

  it('opens the full form from the card and can go back', async () => {
    renderApproval(computeUrl);
    fireEvent.click(
      await screen.findByRole('button', { name: 'Customize permissions' }),
    );
    expect(
      screen.getByRole('radio', { name: 'Images: Write', checked: true }),
    ).toBeTruthy();
    expect(
      screen.getByRole('radio', { name: 'Runs: Read', checked: true }),
    ).toBeTruthy();
    fireEvent.click(
      screen.getByRole('button', { name: 'Reset to Compute preset' }),
    );
    await screen.findByRole('heading', { name: 'Inngest Compute' });
    expect(submissions()).toHaveLength(0);
  });

  it('drops a name typed in the form when going back to the card', async () => {
    renderApproval(computeUrl);
    fireEvent.click(
      await screen.findByRole('button', { name: 'Customize permissions' }),
    );
    fireEvent.change(screen.getByDisplayValue('Inngest CLI'), {
      target: { value: 'x'.repeat(200) },
    });
    fireEvent.click(
      screen.getByRole('button', { name: 'Reset to Compute preset' }),
    );
    fireEvent.click(
      await screen.findByRole('button', { name: 'Approve access' }),
    );
    await screen.findByRole('heading', { name: 'Inngest CLI connected' });
    expect(JSON.parse(String(submissions()[0][1].body))).toMatchObject({
      session_name: 'Inngest CLI',
    });
  });

  it('shows the full form when this user cannot grant a deploy', async () => {
    permissionGroups = [
      { resource: 'images', read: ['images:read:*'], write: [] },
    ];
    renderApproval(computeUrl);
    await screen.findByRole('button', { name: 'Approve' });
    expect(
      screen.queryByRole('heading', { name: 'Inngest Compute' }),
    ).toBeNull();
  });

  it('keeps the Compute card when the code is typed in', async () => {
    const router = renderApproval('/oauth/device?intent=compute');
    fireEvent.change(await screen.findByPlaceholderText('ABCD-EFGH'), {
      target: { value: 'ABCD-EFGH' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Continue' }));
    await screen.findByRole('heading', { name: 'Inngest Compute' });
    expect(router.state.location.search).toMatchObject({ intent: 'compute' });
  });
});
