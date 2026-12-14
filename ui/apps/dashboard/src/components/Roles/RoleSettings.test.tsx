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

const request = vi.fn();
vi.mock('@/queries/useInngestAPIFetch', () => ({
  useInngestAPIFetch: () => request,
}));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  request.mockReset();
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
      members: [member],
      roles: [
        { id: 'org:admin', name: 'Admin' },
        { id: 'org:member', name: 'Member' },
        { id: 'r1', name: 'Read only' },
      ],
      invitations: [],
      groups: [],
      enabled: true,
    }),
  );

  render(
    <QueryClientProvider client={new QueryClient()}>
      <TooltipProvider>
        <RoleSettings />
      </TooltipProvider>
    </QueryClientProvider>,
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
