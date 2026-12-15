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

import { RoleSettings } from './RoleSettings';

vi.mock('@clerk/tanstack-react-start', () => ({
  useAuth: () => ({
    isLoaded: true,
    orgId: 'org',
    userId: 'user',
    orgRole: 'org:admin',
  }),
}));

vi.mock('@/components/FeatureFlags/hooks', () => ({
  useBooleanFlag: () => ({ value: true, isReady: true }),
}));

const manageMembers = vi.fn();
const request = vi.fn();
vi.mock('@/queries/useInngestAPIFetch', () => ({
  useInngestAPIFetch: () => request,
}));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  request.mockReset();
  manageMembers.mockClear();
});

beforeEach(() => {
  vi.stubGlobal(
    'ResizeObserver',
    class {
      observe() {}
      disconnect() {}
    },
  );
  const member = {
    id: 'm1',
    email: 'user@example.com',
    joined: '2026-12-14',
    role: 'org:member',
  };
  request.mockImplementation(async () =>
    Response.json({
      members: [
        member,
        { ...member, id: 'm3', email: 'waiting@example.com', role: '' },
        { ...member, id: 'm2', email: 'reader@example.com', role: 'r1' },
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
      enabled: true,
    }),
  );

  render(
    <QueryClientProvider client={new QueryClient()}>
      <TooltipProvider>
        <RoleSettings onManageMembers={manageMembers} />
      </TooltipProvider>
    </QueryClientProvider>,
  );
});

it('lets an admin revoke an unconfirmed invitation', async () => {
  expect(await screen.findByText(/Delivery unconfirmed/)).toBeTruthy();
  expect(screen.getByText(/Assign a role to give them access/)).toBeTruthy();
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
  expect(screen.queryByRole('option', { name: 'Admin' })).toBeNull();
  fireEvent.click(screen.getByRole('option', { name: 'Read only' }));
}

it('keeps the membership timestamp when changing roles', async () => {
  await chooseReadOnly(/Role for user@example.com/);
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/dashboard/roles/members/m1',
      expect.objectContaining({
        method: 'PUT',
        body: JSON.stringify({ role: 'r1', joined: '2026-12-14' }),
      }),
    ),
  );
});

it('requires an explicit role before sending an invitation', async () => {
  fireEvent.click(await screen.findByRole('button', { name: 'Invite member' }));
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

it('keeps Clerk membership controls within reach for admins', async () => {
  fireEvent.click(
    await screen.findByRole('button', {
      name: 'Manage admins and remove members',
    }),
  );
  expect(manageMembers).toHaveBeenCalledOnce();
});

it('creates a role with just the selected grants', async () => {
  fireEvent.click(await screen.findByRole('button', { name: 'Create role' }));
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
  fireEvent.click(
    await screen.findByRole('button', { name: 'Edit Read only role' }),
  );
  expect(
    (await screen.findByRole<HTMLInputElement>('radio', { name: 'Runs: Read' }))
      .checked,
  ).toBe(true);
  expect(screen.queryByRole('button', { name: 'Delete role' })).toBeNull();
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
