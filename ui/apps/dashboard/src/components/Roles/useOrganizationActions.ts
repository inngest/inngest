import type { useOrganization } from '@clerk/tanstack-react-start';
import { useAuth, useReverification } from '@clerk/tanstack-react-start';
import { useQuery } from '@tanstack/react-query';

import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';

export type Organization = NonNullable<
  ReturnType<typeof useOrganization>['organization']
>;
export type Member = {
  id: string;
  email: string;
  name?: string;
  joined: string;
  role: string;
  clerkUserId?: string;
  roleAfterDemotion?: string;
};
export type Invitation = {
  id: string;
  role: string;
  email: string;
  confirmed: boolean;
  clerkId?: string;
  revoke?: () => Promise<unknown>;
};

export type MemberChange = { member: Member } & (
  | { action: 'remove' | 'leave' | 'promote' }
  | { action: 'demote'; role: string }
);

type MembershipChange = { userId: string; email: string } & (
  | MemberChange
  | { action: 'accept' }
);

export type OrganizationAction =
  | { run: () => Promise<unknown>; sync?: MembershipChange }
  | { run?: never; sync: MembershipChange };

export class MembershipSyncError extends Error {
  constructor(readonly change: MembershipChange, cause?: unknown) {
    super(
      `Clerk saved the change for ${change.email}, but Inngest couldn't confirm it.`,
      { cause },
    );
  }
}

function matches(change: MembershipChange, members: Member[]) {
  const member = members.find((m) => m.clerkUserId === change.userId);
  switch (change.action) {
    case 'promote':
      return member?.role === 'org:admin';
    case 'demote':
      return member?.role === change.role;
    case 'leave':
    case 'remove':
      return !member;
    case 'accept':
      return !!member;
  }
}

async function allPages<T>(
  read: (params: {
    initialPage: number;
    pageSize: number;
  }) => Promise<{ data: T[]; total_count: number }>,
) {
  const rows: T[] = [];
  for (let initialPage = 1; ; initialPage++) {
    const { data, total_count } = await read({ initialPage, pageSize: 50 });
    rows.push(...data);
    if (rows.length >= total_count) return rows;
    if (!data.length) throw new Error('Unable to load the full list.');
  }
}

async function checkOtherAdmin(organization: Organization, userId: string) {
  const { data } = await organization
    .getMemberships({
      role: ['org:admin'],
      pageSize: 2,
    })
    .catch(() => {
      throw new Error('Could not verify the other admins. Try again.');
    });
  const otherAdmin = data.some(
    ({ role, publicUserData }) =>
      role === 'org:admin' &&
      publicUserData?.userId &&
      publicUserData.userId !== userId,
  );
  if (!otherAdmin) {
    throw new Error(
      'Make another member an admin before giving up admin access.',
    );
  }
}

export function useOrganizationActions(
  organization: Organization,
  userId: string,
  directory: { enabled: boolean } | undefined,
  refresh: () => Promise<{ data?: { members: Member[] }; isError: boolean }>,
) {
  const request = useInngestAPIFetch();
  const { getToken } = useAuth();
  const options = {
    enabled: !!directory,
    gcTime: 0,
    retry: false,
    structuralSharing: false,
  };
  const invitations = useQuery({
    ...options,
    queryKey: ['pendingInvitations', organization.id, userId],
    queryFn: () =>
      allPages((page) =>
        organization.getInvitations({ ...page, status: ['pending'] }),
      ),
  });
  const requests = useQuery({
    ...options,
    queryKey: ['membershipRequests', organization.id, userId],
    queryFn: () =>
      allPages((page) =>
        organization.getMembershipRequests({ ...page, status: 'pending' }),
      ),
  });
  const run = useReverification((action: () => Promise<unknown>) => action());
  const apply = async ({ run: update, sync }: OrganizationAction) => {
    const steppingDown = sync?.userId === userId && sync.action === 'demote';
    const leaving = sync?.action === 'leave';
    if (update) {
      if (steppingDown || leaving) await checkOtherAdmin(organization, userId);
      const prepare =
        sync?.action === 'demote' &&
        (directory?.enabled || sync.role !== 'org:member');
      if (prepare) {
        const response = await request(
          `/dashboard/roles/members/${sync.member.id}/demotion`,
          {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              role: sync.role,
              joined: sync.member.joined,
            }),
            signal: AbortSignal.timeout(8000),
          },
        );
        if (!response.ok) {
          await refresh();
          throw new Error(
            'Could not save the new role. Check the member list and try again.',
          );
        }
      }
      try {
        await run(update);
      } catch {
        if (prepare) {
          await refresh();
          throw new Error(
            'Clerk didn’t confirm this change. The selected role is saved for when admin access ends.',
          );
        }
        throw new Error(
          'Could not confirm this change with Clerk. Refresh and try again.',
        );
      }
    }
    if (!sync) return;

    const endpoint = leaving
      ? `/dashboard/roles/members/${sync.member.id}/sync-leave`
      : steppingDown
      ? '/dashboard/roles/members/me/sync-demotion'
      : '/dashboard/roles/members/sync';
    try {
      const response = await request(endpoint, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body:
          steppingDown || leaving
            ? undefined
            : JSON.stringify({ clerkUserId: sync.userId }),
        signal: AbortSignal.timeout(8000),
      });
      if (response.ok) {
        if (leaving) {
          window.location.replace('/organization-list');
          return;
        }
        if (steppingDown) {
          await getToken({ skipCache: true });
          window.location.replace('/');
          return;
        }
        const { data, isError } = await refresh();
        if (!isError && data && matches(sync, data.members)) return;
      }
    } catch (cause) {
      throw new MembershipSyncError(sync, cause);
    }
    throw new MembershipSyncError(sync);
  };

  return { invitations, requests, apply };
}

type ClerkInvitation = Awaited<
  ReturnType<Organization['getInvitations']>
>['data'][number];

export function pendingInvitations(
  local: Invitation[],
  pending: ClerkInvitation[],
  enabled: boolean,
) {
  const sent = new Set(local.map((i) => i.clerkId));
  const unconfirmed = new Set(local.filter((i) => !i.clerkId).map((i) => i.id));
  const outside = pending.filter((invite) => {
    const ref = invite.publicMetadata?.inngestRoleInvitation;
    return (
      !sent.has(invite.id) && !(typeof ref === 'string' && unconfirmed.has(ref))
    );
  });
  return [
    ...local,
    ...outside.map(
      (i): Invitation => ({
        id: i.id,
        email: i.emailAddress,
        role: enabled && i.role === 'org:member' ? '' : i.role,
        confirmed: true,
        revoke: () => i.revoke(),
      }),
    ),
  ];
}
