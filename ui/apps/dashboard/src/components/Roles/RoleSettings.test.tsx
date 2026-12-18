// @vitest-environment jsdom
import { TooltipProvider } from '@inngest/components/Tooltip';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';

import { RoleEditor } from './RoleEditor';
import { RoleSettings } from './RoleSettings';
import { memberRoster } from './useOrganizationActions';

const identity = { orgId: 'org', orgRole: 'org:admin' };
const clerk = {
  id: 'org',
  getInvitations: vi.fn(),
  getMembershipRequests: vi.fn(),
  getMemberships: vi.fn(),
  updateMember: vi.fn(),
  removeMember: vi.fn(),
  leaveOrganization: vi.fn(),
  inviteMember: vi.fn(),
};
const getToken = vi.fn();
const accept = vi.fn();
const reject = vi.fn();
const revoke = vi.fn();

vi.mock('@clerk/tanstack-react-start', () => ({
  useOrganization: () => ({ isLoaded: true, organization: clerk }),
  useUser: () => ({
    user: { id: 'user', leaveOrganization: clerk.leaveOrganization },
  }),
  useReverification: (fn: unknown) => fn,
  useAuth: () => ({
    isLoaded: true,
    ...identity,
    userId: 'user',
    getToken,
  }),
}));

vi.mock('@/components/FeatureFlags/hooks', () => ({
  useBooleanFlag: () => ({ value: true, isReady: true }),
}));

const request = vi.fn();
let readerRole: string;
let otherAdminRole: string;
let teammateSynced: boolean;
let teammateMembershipId: string;
let teammateRole: string;
vi.mock('@/queries/useInngestAPIFetch', () => ({
  useInngestAPIFetch: () => request,
}));

afterEach(() => {
  cleanup();
  document.getElementById('modals')?.remove();
  vi.unstubAllGlobals();
  request.mockReset();
  vi.clearAllMocks();
});

beforeEach(() => {
  identity.orgId = 'org';
  identity.orgRole = 'org:admin';
  readerRole = 'r1';
  otherAdminRole = 'org:admin';
  teammateSynced = false;
  teammateMembershipId = 'om_u3';
  teammateRole = 'org:member';
  clerk.getMemberships.mockImplementation(async ({ initialPage, role }) => {
    const membership = (
      userId: string,
      identifier: string,
      role = 'org:member',
    ) => ({
      id: 'om_' + userId,
      publicUserData: { userId, identifier },
      role,
      createdAt: new Date('2026-12-14T02:03:04.123Z'),
    });
    const admins = [
      membership('user', 'me@example.com', 'org:admin'),
      membership('admin123', 'admin@example.com', otherAdminRole),
    ];
    if (role) return { data: admins.filter((m) => m.role === 'org:admin') };
    return {
      data:
        initialPage === 1
          ? [
              ...admins,
              membership('u1', 'user@example.com'),
              {
                ...membership(
                  'u2',
                  'reader@example.com',
                  readerRole === 'org:admin' ? readerRole : 'org:member',
                ),
                publicUserData: {
                  userId: 'u2',
                  identifier: 'reader@example.com',
                  firstName: 'Sam',
                  lastName: 'Chen',
                },
              },
            ]
          : [
              {
                ...membership('u3', 'teammate@example.com'),
                id: teammateMembershipId,
              },
            ],
      total_count: 5,
    };
  });
  const modals = document.createElement('div');
  modals.id = 'modals';
  document.body.appendChild(modals);
  vi.stubGlobal(
    'ResizeObserver',
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  clerk.getMembershipRequests.mockResolvedValue({
    data: [
      {
        id: 'req',
        publicUserData: { identifier: 'request@example.com', userId: 'u4' },
        accept,
        reject,
      },
    ],
    total_count: 1,
  });
  clerk.getInvitations.mockImplementation(async ({ initialPage }) => ({
    data:
      initialPage === 1
        ? [
            {
              id: 'matching',
              emailAddress: 'pending@example.com',
              role: 'org:member',
              publicMetadata: { inngestRoleInvitation: 'i1' },
              revoke,
            },
          ]
        : [
            {
              id: 'legacy',
              emailAddress: 'legacy@example.com',
              role: 'org:member',
              revoke,
            },
          ],
    total_count: 2,
  }));
  const member = {
    clerkUserId: 'u1',
    id: 'm1',
    email: 'user@example.com',
    clerkMembershipId: 'om_u1',
    role: 'org:member',
  };
  request.mockImplementation(async () =>
    Response.json({
      members: [
        member,
        {
          ...member,
          id: 'self',
          clerkUserId: 'user',
          clerkMembershipId: 'om_user',
          email: 'me@example.com',
          role: 'org:admin',
        },
        {
          ...member,
          id: 'admin',
          clerkUserId: 'admin123',
          clerkMembershipId: 'om_admin123',
          email: 'admin@example.com',
          role: otherAdminRole,
        },
        {
          ...member,
          id: 'old',
          clerkUserId: 'gone',
          clerkMembershipId: 'om_gone',
          email: 'former@example.com',
        },
        ...(teammateSynced
          ? [
              {
                ...member,
                id: 'm3',
                clerkUserId: 'u3',
                clerkMembershipId: teammateMembershipId,
                email: 'teammate@example.com',
                role: teammateRole,
              },
            ]
          : []),
        {
          ...member,
          id: 'm2',
          clerkUserId: 'u2',
          clerkMembershipId: 'om_u2',
          email: 'reader@example.com',
          role: readerRole,
        },
      ],
      roles: [
        {
          id: 'org:admin',
          name: 'Admin',
          grants: ['runs:read:get', 'runs:write:cancel'],
        },
        {
          id: 'org:member',
          name: 'Member',
          grants: ['runs:read:get', 'runs:write:cancel'],
        },
        { id: 'r1', name: 'Read only', grants: ['runs:read:get'] },
      ],
      invitations: [
        {
          id: 'i1',
          email: 'pending@example.com',
          role: 'r1',
          confirmed: false,
        },
      ],
      groups: [
        {
          resource: 'runs',
          read: ['runs:read:get'],
          write: ['runs:write:cancel'],
        },
      ],
    }),
  );

  render(
    <QueryClientProvider client={new QueryClient()}>
      <TooltipProvider delayDuration={0}>
        <RoleSettings />
      </TooltipProvider>
    </QueryClientProvider>,
  );
});

async function openTab(name: RegExp) {
  const tab = await screen.findByRole('tab', { name });
  fireEvent.mouseDown(tab, { button: 0 });
  expect(tab.getAttribute('aria-selected')).toBe('true');
}

it('filters members by name, email and assigned role without changing the counts', async () => {
  const search = screen.getByRole('searchbox', { name: 'Find a member' });
  const table = screen.getByRole('table', { name: 'Members' });
  expect(table.getAttribute('aria-busy')).toBe('true');
  expect(screen.queryByText('No members yet.')).toBeNull();
  await screen.findByRole('tab', { name: /Members 5/ });
  expect(table.getAttribute('aria-busy')).toBe('false');
  expect(screen.getByRole('searchbox')).toBe(search);
  expect(screen.getAllByText('Dec 14, 2026')).toHaveLength(5);
  fireEvent.change(search, { target: { value: '  chen ' } });
  expect(screen.getByText('reader@example.com')).toBeTruthy();
  expect(screen.queryByText('me@example.com')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: /Filter by role/ }));
  fireEvent.click(screen.getByRole('option', { name: 'Member' }));
  expect(screen.getByText('No members match these filters.')).toBeTruthy();
  fireEvent.change(search, { target: { value: 'USER@' } });
  expect(screen.getByText('user@example.com')).toBeTruthy();
  expect(screen.getByRole('tab', { name: /Members 5/ })).toBeTruthy();
  expect(request).toHaveBeenCalledOnce();
});

it('shows assigned member counts and role permissions separately from pending invitations', async () => {
  await openTab(/Roles 3/);
  expect(screen.getByText('Preset roles')).toBeTruthy();
  expect(screen.getByText('Custom roles')).toBeTruthy();
  expect(screen.getAllByText('2 members')).toHaveLength(2);
  expect(screen.getByText('1 member')).toBeTruthy();
  expect(
    screen.getByText('View all available resources without making changes.'),
  ).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'View Member role' }));
  expect(await screen.findByText(/fixed permissions/)).toBeTruthy();
});

it('lets an admin revoke an unconfirmed invitation', async () => {
  await openTab(/Invitations & requests 3/);
  expect(screen.getByText(/Delivery unconfirmed/)).toBeTruthy();
  fireEvent.click(
    screen.getByRole('button', {
      name: 'Revoke invitation for pending@example.com',
    }),
  );
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/dashboard/roles/invitations/i1',
      expect.objectContaining({ method: 'DELETE' }),
    ),
  );
});

async function chooseReadOnly(name: RegExp) {
  fireEvent.click(await screen.findByRole('button', { name }));
  fireEvent.click(screen.getByRole('option', { name: 'Read only' }));
}

it('sends the Clerk membership ID when changing roles', async () => {
  await chooseReadOnly(/Role for user@example.com/);
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/dashboard/roles/members/m1',
      expect.objectContaining({
        method: 'PUT',
        body: JSON.stringify({
          role: 'r1',
          clerkMembershipId: 'om_u1',
        }),
      }),
    ),
  );
});

it('requires an explicit role before sending an invitation', async () => {
  await screen.findByRole('tab', { name: /Members 5/ });
  fireEvent.click(screen.getByRole('button', { name: 'Invite member' }));
  const email = 'new@example.com';
  fireEvent.change(await screen.findByLabelText('Email address'), {
    target: { value: email },
  });
  const send = screen.getByRole('button', { name: 'Send invitation' });
  expect(send.hasAttribute('disabled')).toBe(true);
  await chooseReadOnly(/Invitation role/);
  fireEvent.click(send);
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/dashboard/roles/invitations',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ email, role: 'r1' }),
      }),
    ),
  );
});

it('combines older and role invitations and revokes each through its owner', async () => {
  await openTab(/Invitations & requests 3/);
  const button = await screen.findByRole('button', {
    name: 'Revoke invitation for legacy@example.com',
  });
  expect(screen.getAllByText('pending@example.com')).toHaveLength(1);
  expect(button.closest('tr')?.textContent).toContain('Member');
  expect(screen.getByText('Anyone you accept joins as a Member.')).toBeTruthy();
  fireEvent.click(button);
  await waitFor(() => expect(revoke).toHaveBeenCalledOnce());
  expect(request.mock.calls.some(([_, init]) => init.method === 'DELETE')).toBe(
    false,
  );
});

it('invites an admin through Clerk', async () => {
  await screen.findByRole('tab', { name: /Members 5/ });
  fireEvent.click(screen.getByRole('button', { name: 'Invite member' }));
  fireEvent.change(await screen.findByLabelText('Email address'), {
    target: { value: 'newadmin@example.com' },
  });
  fireEvent.click(screen.getByRole('button', { name: /Invitation role/ }));
  fireEvent.click(screen.getByRole('option', { name: 'Admin' }));
  fireEvent.click(screen.getByRole('button', { name: 'Send invitation' }));
  await waitFor(() =>
    expect(clerk.inviteMember).toHaveBeenCalledWith({
      role: 'org:admin',
      emailAddress: 'newadmin@example.com',
    }),
  );
});

it.each(['Accept', 'Decline'])('%s a join request in place', async (label) => {
  await openTab(/Invitations & requests 3/);
  fireEvent.click(
    await screen.findByRole('button', {
      name: label + ' request from request@example.com',
    }),
  );
  await waitFor(() =>
    expect(label === 'Accept' ? accept : reject).toHaveBeenCalledOnce(),
  );
  expect(clerk.updateMember).not.toHaveBeenCalled();
});

async function promote() {
  fireEvent.click(
    await screen.findByRole('button', { name: /Role for reader@example.com/ }),
  );
  fireEvent.click(screen.getByRole('option', { name: 'Admin' }));
  return screen.findByRole('button', { name: 'Make admin' });
}

const syncPath = '/dashboard/roles/members/sync';

it('matches a rejoining member to the new invitation, never their old role', () => {
  const membership = {
    id: 'om_current',
    role: 'org:member',
    createdAt: new Date('2026-12-18T12:00:00Z'),
    publicUserData: {
      userId: 'u1',
      identifier: 'user@example.com',
      firstName: null,
      lastName: null,
    },
    publicMetadata: { inngestRoleInvitation: 'new' },
  };
  const old = {
    clerkUserId: 'u1',
    email: 'user@example.com',
    id: 'm1',
    clerkMembershipId: 'om_previous',
    role: 'old-role',
  };
  const invite = {
    id: 'new',
    email: 'user@example.com',
    role: 'restricted',
    confirmed: true,
  };
  const { roster, invitations } = memberRoster([membership], [old], [invite]);
  expect(roster[0]).toMatchObject({ role: 'restricted', local: undefined });
  expect(invitations).toEqual([]);
  expect(memberRoster([membership], [old], []).roster[0].role).toBe('unknown');
});

it('lists all Clerk pages without writing missing memberships or showing departed users', async () => {
  const role = await screen.findByRole('button', {
    name: /Role for teammate@example.com/,
  });
  expect(role.textContent).toContain('Member');
  expect(screen.queryByText('former@example.com')).toBeNull();
  expect(clerk.getMemberships).toHaveBeenCalledWith({
    initialPage: 2,
    pageSize: 50,
  });
  expect(request).toHaveBeenCalledOnce();
});

it('shows Clerk admins without reusing a previous membership for role changes', () => {
  const membership = {
    id: 'om_current',
    role: 'org:admin',
    createdAt: new Date('2026-04-02T15:41:17.020Z'),
    publicUserData: {
      userId: 'user',
      identifier: 'me@example.com',
      firstName: null,
      lastName: null,
    },
    publicMetadata: {},
  };
  const old = {
    id: 'self',
    clerkMembershipId: 'om_previous',
    role: 'org:admin',
    email: 'me@example.com',
    clerkUserId: 'user',
  };
  const { roster } = memberRoster([membership], [old], []);
  expect(roster[0]).toMatchObject({ role: 'org:admin', local: undefined });
  const same = { ...old, clerkMembershipId: membership.id };
  expect(memberRoster([membership], [same], []).roster[0].local).toEqual(same);
});

it('syncs only the selected member before assigning their first custom role', async () => {
  await screen.findByRole('tab', { name: /Members 5/ });
  request.mockImplementationOnce(async () => {
    teammateSynced = true;
    return new Response(null, { status: 204 });
  });
  await chooseReadOnly(/Role for teammate@example.com/);
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/dashboard/roles/members/m3',
      expect.objectContaining({
        method: 'PUT',
        body: JSON.stringify({
          role: 'r1',
          clerkMembershipId: 'om_u3',
        }),
      }),
    ),
  );
  expect(request).toHaveBeenNthCalledWith(
    2,
    syncPath,
    expect.objectContaining({
      method: 'POST',
      body: JSON.stringify({ clerkUserId: 'u3' }),
    }),
  );
});

it('stops a pending change if the member rejoins while syncing', async () => {
  await screen.findByRole('tab', { name: /Members 5/ });
  request.mockImplementationOnce(async () => {
    teammateSynced = true;
    teammateMembershipId = 'om_rejoined';
    return new Response(null, { status: 204 });
  });
  await chooseReadOnly(/Role for teammate@example.com/);
  expect(
    await screen.findByText(/membership could not be confirmed/),
  ).toBeTruthy();
  expect(
    request.mock.calls.some(([url]) => url === '/dashboard/roles/members/m3'),
  ).toBe(false);
});

it('does not overwrite a custom role found during sync', async () => {
  await screen.findByRole('tab', { name: /Members 5/ });
  request.mockImplementationOnce(async () => {
    teammateSynced = true;
    teammateRole = 'r1';
    return new Response(null, { status: 204 });
  });
  fireEvent.click(
    await screen.findByRole('button', {
      name: /Role for teammate@example.com/,
    }),
  );
  fireEvent.click(screen.getByRole('option', { name: 'Admin' }));
  fireEvent.click(await screen.findByRole('button', { name: 'Make admin' }));
  expect(
    await screen.findByText(/membership could not be confirmed/),
  ).toBeTruthy();
  expect(clerk.updateMember).not.toHaveBeenCalled();
  expect(request.mock.calls.some(([, init]) => init.method === 'PUT')).toBe(
    false,
  );
});

it('waits for the saved role before closing', async () => {
  const confirm = await promote();
  expect(screen.queryByLabelText('Remove me@example.com')).toBeNull();
  expect(clerk.updateMember).not.toHaveBeenCalled();
  let finish!: (response: Response) => void;
  request.mockImplementationOnce(
    () =>
      new Promise<Response>((resolve) => {
        finish = resolve;
      }),
  );
  fireEvent.click(confirm);
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      syncPath,
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ clerkUserId: 'u2' }),
      }),
    ),
  );
  expect(clerk.updateMember).toHaveBeenCalledWith({
    userId: 'u2',
    role: 'org:admin',
  });
  expect(confirm.hasAttribute('disabled')).toBe(true);
  expect(screen.getByRole('alertdialog')).toBeTruthy();
  readerRole = 'org:admin';
  finish(new Response(null, { status: 204 }));
  await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
  expect(
    screen.getByRole('button', { name: /Role for reader@example.com/ })
      .textContent,
  ).toContain('Admin');
  expect(screen.queryByText('Retry sync')).toBeNull();
});

it.each([204, 503])(
  'retries only the sync when the role is unconfirmed (%s)',
  async (status) => {
    const confirm = await promote();
    request.mockResolvedValueOnce(new Response(null, { status }));
    fireEvent.click(confirm);
    const retry = await screen.findByRole('button', { name: 'Retry sync' });
    readerRole = 'org:admin';
    fireEvent.click(retry);
    await waitFor(() =>
      expect(
        screen.getByRole('button', { name: /Role for reader@example.com/ })
          .textContent,
      ).toContain('Admin'),
    );
    expect(request.mock.calls.filter(([url]) => url === syncPath)).toHaveLength(
      2,
    );
    expect(clerk.updateMember).toHaveBeenCalledOnce();
  },
);

it('demotes another admin to Member through the backend', async () => {
  fireEvent.click(
    await screen.findByRole('button', { name: /Role for admin@example.com/ }),
  );
  expect(screen.getByRole('option', { name: 'Read only' })).toBeTruthy();
  fireEvent.click(screen.getByRole('option', { name: 'Member' }));
  const confirm = await screen.findByRole('button', {
    name: 'Remove admin access',
  });
  expect(screen.getByText(/will have the Member role/)).toBeTruthy();
  otherAdminRole = 'org:member';
  fireEvent.click(confirm);
  expect(clerk.updateMember).not.toHaveBeenCalled();
  const locked = await screen.findByLabelText('Why is my role locked?');
  fireEvent.focus(locked);
  expect((await screen.findByRole('tooltip')).textContent).toContain(
    'Make another member an admin',
  );
  expect(
    screen.getByRole<HTMLButtonElement>('button', {
      name: 'Leave organization',
    }).disabled,
  ).toBe(true);
  expect(request).toHaveBeenCalledWith(
    '/dashboard/roles/members/admin/demote',
    expect.objectContaining({
      method: 'PUT',
      body: JSON.stringify({
        role: 'org:member',
        clerkMembershipId: 'om_admin123',
      }),
    }),
  );
  expect(
    screen.getByRole<HTMLButtonElement>('button', {
      name: /Role for me@example.com/,
    }).disabled,
  ).toBe(true);
});

async function stepDown() {
  fireEvent.click(
    await screen.findByRole('button', { name: /Role for me@example.com/ }),
  );
  expect(screen.getByRole('option', { name: 'Member' })).toBeTruthy();
  fireEvent.click(screen.getByRole('option', { name: 'Read only' }));
  return screen.findByRole('button', { name: 'Give up admin access' });
}

it('steps down to a custom role in one request and refreshes the session', async () => {
  const replace = vi.fn();
  vi.stubGlobal('location', { ...window.location, replace });
  const confirm = await stepDown();
  expect(screen.getByText(/You’ll have the Read only role/)).toBeTruthy();
  request.mockResolvedValueOnce(new Response(null, { status: 204 }));
  fireEvent.click(confirm);
  await waitFor(() => expect(replace).toHaveBeenCalledWith('/'));
  expect(getToken).toHaveBeenCalledWith({ skipCache: true });
  expect(clerk.updateMember).not.toHaveBeenCalled();
  expect(
    request.mock.calls.filter(([, init]) => init?.method === 'PUT'),
  ).toEqual([
    [
      '/dashboard/roles/members/self/demote',
      expect.objectContaining({
        body: JSON.stringify({ role: 'r1', clerkMembershipId: 'om_user' }),
      }),
    ],
  ]);
  expect(request.mock.calls.some(([path]) => path.includes('/sync'))).toBe(
    false,
  );
});

it('retries only the status check if Clerk may have demoted the caller', async () => {
  const replace = vi.fn();
  vi.stubGlobal('location', { ...window.location, replace });
  const confirm = await stepDown();
  request.mockResolvedValueOnce(new Response(null, { status: 504 }));
  fireEvent.click(confirm);
  const retry = await screen.findByRole('button', { name: 'Retry sync' });
  expect(replace).not.toHaveBeenCalled();
  expect(screen.queryByText('pending@example.com')).toBeNull();
  request.mockResolvedValueOnce(new Response(null, { status: 204 }));
  fireEvent.click(retry);
  await waitFor(() => expect(replace).toHaveBeenCalledWith('/'));
  expect(request).toHaveBeenCalledWith(
    '/dashboard/roles/members/me/sync-demotion',
    expect.objectContaining({ method: 'POST' }),
  );
  expect(clerk.updateMember).not.toHaveBeenCalled();
  expect(
    request.mock.calls.filter(([url]) => url.endsWith('/demote')),
  ).toHaveLength(1);
});

it('returns to the member list when a retry confirms the caller is still an admin', async () => {
  const confirm = await stepDown();
  request.mockRejectedValueOnce(new Error('connection lost'));
  fireEvent.click(confirm);
  const retry = await screen.findByRole('button', { name: 'Retry sync' });
  request.mockResolvedValueOnce(new Response(null, { status: 409 }));
  fireEvent.click(retry);
  expect(await screen.findByText(/Admin access is unchanged/)).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: 'Back to members' }));
  expect(
    await screen.findByRole('button', { name: /Role for me@example.com/ }),
  ).toBeTruthy();
  expect(screen.queryByText('Retry sync')).toBeNull();
  expect(
    request.mock.calls.filter(([url]) => url.endsWith('/demote')),
  ).toHaveLength(1);
});

it('stops retrying when Clerk confirms another admin kept their role', async () => {
  await chooseReadOnly(/Role for admin@example.com/);
  const confirm = await screen.findByRole('button', {
    name: 'Remove admin access',
  });
  request.mockResolvedValueOnce(new Response(null, { status: 504 }));
  fireEvent.click(confirm);
  const retry = await screen.findByRole('button', { name: 'Retry sync' });
  request.mockResolvedValueOnce(new Response(null, { status: 204 }));
  fireEvent.click(retry);
  expect(await screen.findByText(/Admin access is unchanged/)).toBeTruthy();
  expect(screen.queryByText('Retry sync')).toBeNull();
  expect(
    request.mock.calls.filter(([url]) => url.endsWith('/demote')),
  ).toHaveLength(1);
});

it('shows a rejected demotion without suggesting the role is saved', async () => {
  await chooseReadOnly(/Role for admin@example.com/);
  const confirm = await screen.findByRole('button', {
    name: 'Remove admin access',
  });
  request.mockResolvedValueOnce(
    new Response('Clerk rejected the role change.', { status: 502 }),
  );
  fireEvent.click(confirm);
  expect(await screen.findByText(/Clerk rejected/)).toBeTruthy();
  expect(screen.queryByText('Retry sync')).toBeNull();
  expect(clerk.updateMember).not.toHaveBeenCalled();
  expect(request.mock.calls.some(([path]) => path === syncPath)).toBe(false);
});

it('keeps admin access if the role could not be saved', async () => {
  const confirm = await stepDown();
  request.mockResolvedValueOnce(new Response(null, { status: 409 }));
  fireEvent.click(confirm);
  expect(await screen.findByText(/Could not save the new role/)).toBeTruthy();
  expect(clerk.updateMember).not.toHaveBeenCalled();
});

it('leaves the organization after confirmation and retries only the departure check', async () => {
  const replace = vi.fn();
  vi.stubGlobal('location', { ...window.location, replace });
  fireEvent.click(
    await screen.findByRole('button', { name: 'Leave organization' }),
  );
  expect(await screen.findByText(/invite you back/)).toBeTruthy();
  expect(clerk.leaveOrganization).not.toHaveBeenCalled();
  clerk.leaveOrganization.mockImplementationOnce(async () => {
    identity.orgId = 'another';
  });
  request.mockResolvedValueOnce(new Response(null, { status: 503 }));
  fireEvent.click(screen.getByRole('button', { name: 'Leave organization' }));
  const retry = await screen.findByRole('button', { name: 'Retry sync' });
  expect(clerk.getMemberships).toHaveBeenCalledWith({
    role: ['org:admin'],
    pageSize: 2,
  });
  expect(clerk.leaveOrganization).toHaveBeenCalledWith('org');
  expect(clerk.removeMember).not.toHaveBeenCalled();
  expect(replace).not.toHaveBeenCalled();
  expect(request).toHaveBeenCalledWith(
    '/dashboard/roles/members/self/sync-leave',
    expect.objectContaining({ method: 'POST' }),
  );
  fireEvent.click(retry);
  await waitFor(() =>
    expect(replace).toHaveBeenCalledWith('/organization-list'),
  );
  expect(clerk.leaveOrganization).toHaveBeenCalledOnce();
});

it('lets another admin remove an admin only after confirmation', async () => {
  const remove = await screen.findByRole('button', {
    name: 'Remove admin@example.com',
  });
  fireEvent.focus(remove);
  expect(await screen.findByRole('tooltip')).toBeTruthy();
  fireEvent.blur(remove);
  await waitFor(() => expect(screen.queryByRole('tooltip')).toBeNull());
  fireEvent.pointerMove(remove, { pointerType: 'mouse' });
  expect((await screen.findByRole('tooltip')).textContent).toContain(
    'Remove from organization',
  );
  fireEvent.click(remove);
  const confirm = await screen.findByRole('button', { name: 'Remove member' });
  expect(clerk.removeMember).not.toHaveBeenCalled();
  fireEvent.click(confirm);
  await waitFor(() =>
    expect(clerk.removeMember).toHaveBeenCalledWith('admin123'),
  );
});

it('keeps the current role when Clerk rejects the change', async () => {
  clerk.updateMember.mockRejectedValueOnce(new Error('Rejected'));
  fireEvent.click(await promote());
  expect(await screen.findByText(/Could not confirm this change/)).toBeTruthy();
  expect(request.mock.calls.some(([path]) => path === syncPath)).toBe(false);
  expect(
    screen.getByRole('button', { name: /Role for reader@example.com/ })
      .textContent,
  ).toContain('Read only');
});

it('creates a role with just the selected grants', async () => {
  await openTab(/Roles 3/);
  fireEvent.click(screen.getByRole('button', { name: 'Create new role' }));
  fireEvent.change(await screen.findByLabelText('Role name'), {
    target: { value: 'Observer' },
  });
  fireEvent.click(screen.getByRole('radio', { name: 'Runs: Read' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save role' }));
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/dashboard/roles/',
      expect.objectContaining({
        method: 'POST',
        body: JSON.stringify({ name: 'Observer', grants: ['runs:read:get'] }),
      }),
    ),
  );
});

it('updates grants but prevents deleting an assigned role', async () => {
  await openTab(/Roles 3/);
  fireEvent.click(screen.getByRole('button', { name: 'Edit Read only role' }));
  expect(
    (await screen.findByRole<HTMLInputElement>('radio', { name: 'Runs: Read' }))
      .checked,
  ).toBe(true);
  expect(screen.queryByRole('button', { name: 'Delete role' })).toBeNull();
  expect(screen.queryByText('Clear reserved role')).toBeNull();
  expect(
    screen.getByText(/Saving changes affects reader@example.com/),
  ).toBeTruthy();
  fireEvent.click(screen.getByRole('radio', { name: 'Runs: Write' }));
  fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/dashboard/roles/r1',
      expect.objectContaining({
        method: 'PUT',
        body: JSON.stringify({
          name: 'Read only',
          grants: ['runs:read:get', 'runs:write:cancel'],
        }),
      }),
    ),
  );
});

it('keeps older grants on rename and asks before expanding them', async () => {
  const save = vi.fn();
  const old = ['runs:read:get', 'insights:read:query'];
  render(
    <TooltipProvider delayDuration={0}>
      <RoleEditor
        busy={false}
        role={{ name: 'Legacy', id: 'old', grants: old }}
        groups={[
          {
            resource: 'runs',
            read: ['runs:read:get', 'runs:read:get_trace'],
            write: ['runs:write:cancel'],
          },
          { resource: 'insights', read: ['insights:read:query'], write: [] },
        ]}
        assigned={[]}
        close={vi.fn()}
        save={save}
      />
    </TooltipProvider>,
  );
  const button = screen.getByRole<HTMLButtonElement>('button', {
    name: 'Save changes',
  });
  fireEvent.change(screen.getByDisplayValue('Legacy'), {
    target: { value: 'Renamed' },
  });
  fireEvent.click(button);
  expect(save).toHaveBeenCalledWith(
    expect.objectContaining({ body: { name: 'Renamed', grants: old } }),
  );
  fireEvent.click(screen.getByRole('checkbox', { name: /view run traces/ }));
  expect(button.disabled).toBe(true);
  fireEvent.click(screen.getByRole('radio', { name: 'Insights: None' }));
  fireEvent.click(screen.getByRole('radio', { name: 'Runs: Write' }));
  expect(button.disabled).toBe(true);
  fireEvent.click(screen.getByRole('checkbox', { name: /view run traces/ }));
  expect(button.disabled).toBe(false);
  fireEvent.click(screen.getByRole('radio', { name: 'Insights: Read' }));
  expect(button.disabled).toBe(true);
  expect(
    screen.getByText(/Select Read or Write for both Events and Runs/),
  ).toBeTruthy();
});

it('keeps bulk actions separate from individual runs and preserves older grants', () => {
  const save = vi.fn();
  const functions = {
    resource: 'functions',
    read: ['functions:read:get', 'replays:read:get', 'cancellations:read:list'],
    write: [
      'functions:write:pause',
      'runs:write:replay',
      'runs:write:bulk_cancel',
    ],
  };
  const runs = {
    resource: 'runs',
    read: ['runs:read:get'],
    write: ['runs:write:cancel', 'runs:write:rerun'],
  };
  const old = [
    ...runs.read,
    ...runs.write,
    'runs:write:replay',
    'runs:write:bulk_cancel',
  ];
  render(
    <RoleEditor
      busy={false}
      role={{ name: 'Support', id: 'old', grants: old }}
      groups={[functions, runs]}
      assigned={[]}
      close={vi.fn()}
      save={save}
    />,
  );
  expect(screen.getByText(/Rerun or cancel individual runs/)).toBeTruthy();
  expect(screen.getByText(/Invoke, pause, resume/)).toBeTruthy();
  expect(screen.queryByText(/write bulk cancel/)).toBeNull();
  const submit = screen.getByRole<HTMLButtonElement>('button', {
    name: 'Save changes',
  });
  fireEvent.click(submit);
  expect(save).toHaveBeenLastCalledWith(
    expect.objectContaining({ body: { name: 'Support', grants: old } }),
  );
  fireEvent.click(screen.getByRole('radio', { name: 'Runs: Read' }));
  expect(submit.disabled).toBe(true);
  expect(
    screen.getByRole('checkbox', { name: /pause functions/ }),
  ).toBeTruthy();
  fireEvent.click(screen.getByRole('radio', { name: 'Functions: None' }));
  fireEvent.click(screen.getByRole('radio', { name: 'Runs: Write' }));
  fireEvent.click(submit);
  expect(save).toHaveBeenLastCalledWith(
    expect.objectContaining({
      body: { name: 'Support', grants: [...runs.read, ...runs.write] },
    }),
  );
  fireEvent.click(screen.getByRole('radio', { name: 'Functions: Write' }));
  fireEvent.click(screen.getByRole('checkbox', { name: /pause functions/ }));
  fireEvent.click(submit);
  expect(save).toHaveBeenLastCalledWith(
    expect.objectContaining({
      body: {
        name: 'Support',
        grants: [
          ...functions.read,
          ...functions.write,
          ...runs.read,
          ...runs.write,
        ].sort(),
      },
    }),
  );
});
