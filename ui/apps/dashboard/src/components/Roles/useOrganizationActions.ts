import type { useOrganization } from '@clerk/tanstack-react-start';
import { useAuth, useReverification } from '@clerk/tanstack-react-start';
import { useQuery } from '@tanstack/react-query';

import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';

export type Organization = NonNullable<
  ReturnType<typeof useOrganization>['organization']
>;
export type LocalMember = {
  id: string;
  email: string;
  name?: string;
  clerkMembershipId?: string;
  role: string;
  clerkUserId?: string;
};
export type Member = {
  clerkMembershipId: string;
  clerkUserId: string;
  email: string;
  name?: string;
  joined: string;
  role: string;
  local?: LocalMember;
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
  | { run: () => Promise<unknown>; sync?: MembershipChange; retry?: never }
  | { run?: never; sync: MembershipChange; retry?: boolean };

export class MembershipSyncError extends Error {
  constructor(readonly change: MembershipChange, cause?: unknown) {
    super(
      change.action === 'demote'
        ? `Could not confirm the role change for ${change.email}.`
        : `Clerk saved the change for ${change.email}, but Inngest couldn't confirm it.`,
      { cause },
    );
  }
}

type DirectoryMembers = { members: LocalMember[]; roster: Member[] };

function matches(
  change: MembershipChange,
  { members, roster }: DirectoryMembers,
) {
  const member = roster.find((m) => m.clerkUserId === change.userId);
  switch (change.action) {
    case 'promote':
      return (
        member?.clerkMembershipId === change.member.clerkMembershipId &&
        member.local?.role === 'org:admin'
      );
    case 'demote':
      return (
        member?.clerkMembershipId === change.member.clerkMembershipId &&
        member.local?.role === change.role
      );
    case 'leave':
    case 'remove':
      return !member && !members.some((m) => m.clerkUserId === change.userId);
    case 'accept':
      return !!member?.local;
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

export async function loadMemberships(
  organization: Organization,
  signal: AbortSignal,
) {
  try {
    return await Promise.race([
      allPages((page) => {
        signal.throwIfAborted();
        return organization.getMemberships(page);
      }),
      new Promise<never>((_, reject) => {
        signal.addEventListener('abort', () => reject(signal.reason), {
          once: true,
        });
      }),
    ]);
  } catch {
    throw new Error('Could not load members from Clerk. Try again.');
  }
}

type ClerkMember = Awaited<ReturnType<typeof loadMemberships>>[number];
type Membership = Pick<
  ClerkMember,
  'id' | 'role' | 'createdAt' | 'publicMetadata'
> & {
  publicUserData?: Pick<
    NonNullable<ClerkMember['publicUserData']>,
    'userId' | 'identifier' | 'firstName' | 'lastName'
  >;
};

function currentMembership(
  row: LocalMember | undefined,
  role: string,
  clerkMembershipId: string,
) {
  if (!row || (row.role === 'org:admin') !== (role === 'org:admin')) return;
  if (row.clerkMembershipId === clerkMembershipId) return row;
}

export function memberRoster(
  memberships: Membership[],
  members: LocalMember[],
  invitations: Invitation[],
) {
  const byUser = new Map(members.map((m) => [m.clerkUserId, m]));
  const pending = new Map(invitations.map((i) => [i.id, i]));
  const roster = memberships.map(
    ({ id, publicUserData, role, createdAt, publicMetadata }): Member => {
      if (!id || !publicUserData?.userId)
        throw new Error('Could not identify a member. Try again.');
      const { userId, identifier, firstName, lastName } = publicUserData;
      const row = byUser.get(userId);
      const local = currentMembership(row, role, id);
      const ref = publicMetadata?.inngestRoleInvitation;
      const invite = typeof ref === 'string' ? pending.get(ref) : undefined;
      if (invite) pending.delete(invite.id);
      const memberRole =
        local?.role ?? invite?.role ?? (ref ? 'unknown' : 'org:member');
      return {
        clerkMembershipId: id,
        clerkUserId: userId,
        email: identifier || local?.email || userId,
        name: [firstName, lastName].filter(Boolean).join(' ') || local?.name,
        joined: createdAt.toISOString(),
        role:
          role === 'org:member'
            ? memberRole
            : role === 'org:admin'
            ? role
            : 'unknown',
        local,
      };
    },
  );
  return { roster, invitations: Array.from(pending.values()) };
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
  localMembers: LocalMember[] | undefined,
  refresh: () => Promise<{ data?: DirectoryMembers; isError: boolean }>,
) {
  const request = useInngestAPIFetch();
  const { getToken } = useAuth();
  const options = {
    enabled: !!localMembers,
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
  const syncMember = (clerkUserId: string) =>
    request('/dashboard/roles/members/sync', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ clerkUserId }),
      signal: AbortSignal.timeout(8000),
    });

  const ensureLocal = async (member: Member) => {
    if (member.local) return member.local;
    const response = await syncMember(member.clerkUserId);
    if (!response.ok)
      throw new Error('Could not verify this membership. Try again.');
    const { data, isError } = await refresh();
    const current = data?.roster.find(
      (m) => m.clerkUserId === member.clerkUserId,
    );
    if (
      isError ||
      !current?.local ||
      current.clerkMembershipId !== member.clerkMembershipId ||
      current.role !== member.role
    ) {
      throw new Error(
        'The membership could not be confirmed. Check the member list and try again.',
      );
    }
    return current.local;
  };
  const apply = async ({ run: update, sync, retry }: OrganizationAction) => {
    const steppingDown = sync?.userId === userId && sync.action === 'demote';
    const leaving = sync?.action === 'leave';
    const leavingId =
      leaving && localMembers?.find((m) => m.clerkUserId === userId)?.id;
    if (leaving && !leavingId) {
      throw new Error(
        'Could not confirm your membership. Refresh and try again.',
      );
    }
    if (sync?.action === 'demote' && !retry) {
      const local = await ensureLocal(sync.member);
      let response: Response;
      try {
        response = await request(
          `/dashboard/roles/members/${local.id}/demote`,
          {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              role: sync.role,
              clerkMembershipId: sync.member.clerkMembershipId,
            }),
            signal: AbortSignal.timeout(10000),
          },
        );
      } catch (cause) {
        throw new MembershipSyncError(sync, cause);
      }
      if (response.status === 504) throw new MembershipSyncError(sync);
      if (!response.ok) {
        await refresh();
        throw new Error(
          (await response.text()).trim() || 'Could not save the new role.',
        );
      }
    } else if (update) {
      if (leaving) await checkOtherAdmin(organization, userId);
      if (sync?.action === 'promote') await ensureLocal(sync.member);
      try {
        await run(update);
      } catch {
        throw new Error(
          'Could not confirm this change with Clerk. Refresh and try again.',
        );
      }
    }
    if (!sync) return;

    const unchanged = new Error(
      'Admin access is unchanged. Try the role change again.',
    );
    try {
      if (sync.action !== 'demote' || retry) {
        const response =
          leaving || steppingDown
            ? await request(
                leaving
                  ? `/dashboard/roles/members/${leavingId}/sync-leave`
                  : '/dashboard/roles/members/me/sync-demotion',
                { method: 'POST', signal: AbortSignal.timeout(8000) },
              )
            : await syncMember(sync.userId);
        if (steppingDown && response.status === 409) throw unchanged;
        if (!response.ok) throw new Error('Could not sync membership.');
      }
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
      if (!isError && data) {
        if (matches(sync, data)) return;
        if (
          retry &&
          sync.action === 'demote' &&
          data.roster.some(
            (m) =>
              m.clerkMembershipId === sync.member.clerkMembershipId &&
              m.local?.role === 'org:admin',
          )
        )
          throw unchanged;
      }
    } catch (cause) {
      if (cause === unchanged) throw cause;
      throw new MembershipSyncError(sync, cause);
    }
    throw new MembershipSyncError(sync);
  };

  return { invitations, requests, apply, ensureLocal };
}

type ClerkInvitation = Awaited<
  ReturnType<Organization['getInvitations']>
>['data'][number];

export function pendingInvitations(
  local: Invitation[],
  pending: ClerkInvitation[],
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
        role: i.role,
        confirmed: true,
        revoke: () => i.revoke(),
      }),
    ),
  ];
}
