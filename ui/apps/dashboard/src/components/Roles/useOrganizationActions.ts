import { useEffect, useState } from 'react';
import type { useOrganization } from '@clerk/tanstack-react-start';
import { useReverification } from '@clerk/tanstack-react-start';
import { useQuery } from '@tanstack/react-query';

export type Organization = NonNullable<
  ReturnType<typeof useOrganization>['organization']
>;
export type Member = {
  id: string;
  email: string;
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

type PendingChange = {
  userId: string;
  email: string;
  action: 'promote' | 'demote' | 'remove' | 'accept';
};

export type OrganizationAction = {
  run: () => Promise<unknown>;
  sync?: PendingChange;
};

function needsSync(change: PendingChange, members: Member[]) {
  const member = members.find((m) => m.clerkUserId === change.userId);
  switch (change.action) {
    case 'promote':
      return member?.role !== 'org:admin';
    case 'demote':
      return member?.role === 'org:admin';
    case 'remove':
      return !!member;
    case 'accept':
      return !member;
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

export function useOrganizationActions(
  organization: Organization,
  userId: string,
  members: Member[] | undefined,
  refresh: (options: { cancelRefetch: boolean }) => Promise<unknown>,
) {
  const [changes, setChanges] = useState<PendingChange[]>([]);
  const [refreshUntil, setRefreshUntil] = useState(0);
  const options = {
    enabled: !!members,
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
  const run = useReverification((action: OrganizationAction) => action.run());
  const apply = async (action: OrganizationAction) => {
    try {
      await run(action);
    } catch {
      throw new Error(
        'Could not confirm this change with Clerk. Refresh and try again.',
      );
    }
    const { sync } = action;
    if (sync) {
      setChanges((current) => [
        ...current.filter((c) => c.userId !== sync.userId),
        sync,
      ]);
      setRefreshUntil(Date.now() + 10000);
    }
  };

  useEffect(() => {
    if (!changes.length || !members) return;
    const waiting = changes.filter((c) => needsSync(c, members));
    if (waiting.length !== changes.length) {
      setChanges(waiting);
      return;
    }
    if (Date.now() >= refreshUntil) return;
    const timer = setInterval(() => {
      if (Date.now() >= refreshUntil) clearInterval(timer);
      else void refresh({ cancelRefetch: false });
    }, 2000);
    return () => clearInterval(timer);
  }, [changes, members, refresh, refreshUntil]);
  return { changes, invitations, requests, apply };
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
