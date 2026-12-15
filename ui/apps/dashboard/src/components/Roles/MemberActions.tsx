import { Button } from '@inngest/components/Button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@inngest/components/DropdownMenu';
import { menuDangerItemClassName } from '@inngest/components/DropdownMenu/menuStyles';
import { AlertModal } from '@inngest/components/Modal';
import {
  RiMore2Line,
  RiShieldUserLine,
  RiUserUnfollowLine,
} from '@remixicon/react';

import type {
  Member,
  Organization,
  OrganizationAction,
} from './useOrganizationActions';
import type { Role } from './RoleEditor';

export type MemberChange = {
  member: Member;
  action: 'remove' | 'promote' | 'demote';
};

export function MemberActions({
  member,
  busy,
  select,
}: {
  member: Member;
  busy: boolean;
  select: (change: MemberChange) => void;
}) {
  const admin = member.role === 'org:admin';
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          aria-label={'Actions for ' + member.email}
          kind="secondary"
          appearance="ghost"
          size="small"
          disabled={busy}
          icon={<RiMore2Line />}
        />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuItem
          onSelect={() =>
            select({ member, action: admin ? 'demote' : 'promote' })
          }
        >
          <RiShieldUserLine className="h-4 w-4" />
          {admin ? 'Remove admin access' : 'Make admin'}
        </DropdownMenuItem>
        <DropdownMenuSeparator />
        <DropdownMenuItem
          className={menuDangerItemClassName}
          onSelect={() => select({ member, action: 'remove' })}
        >
          <RiUserUnfollowLine className="h-4 w-4" />
          Remove member
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

export function MemberConfirmation({
  change,
  organization,
  roles,
  close,
  save,
}: {
  change: MemberChange;
  organization: Organization;
  roles: Role[];
  close: () => void;
  save: (action: OrganizationAction) => void;
}) {
  const { action, member } = change;
  const { clerkUserId: userId, email } = member;
  if (!userId) return null;
  const after = roles.find((r) => r.id === member.roleAfterDemotion);
  const label = {
    remove: 'Remove member',
    demote: 'Remove admin access',
    promote: 'Make admin',
  }[action];
  const details = {
    remove: `${email} will lose access to this organization and all its environments.`,
    promote: `${email} will have full access to all environments, including production, and can manage members and roles.`,
    demote: after
      ? `${email} will have the ${after.name} role across all environments.`
      : `${email} will need a role before they can access apps and data.`,
  };
  return (
    <AlertModal
      isOpen
      className="w-full max-w-md [overflow-wrap:anywhere]"
      title={label + '?'}
      description={details[action]}
      cancelButtonLabel="Cancel"
      confirmButtonLabel={label}
      confirmButtonKind={action === 'promote' ? 'primary' : 'danger'}
      onClose={close}
      onSubmit={() =>
        save({
          sync: { userId, email, action },
          run: () =>
            action === 'remove'
              ? organization.removeMember(userId)
              : organization.updateMember({
                  userId,
                  role: action === 'promote' ? 'org:admin' : 'org:member',
                }),
        })
      }
    />
  );
}
