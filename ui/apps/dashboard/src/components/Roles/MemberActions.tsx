import { Button } from '@inngest/components/Button';
import { AlertModal } from '@inngest/components/Modal';
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@inngest/components/Tooltip';
import { RiUserUnfollowLine } from '@remixicon/react';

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
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <Button
          aria-label={'Remove ' + member.email}
          kind="danger"
          appearance="ghost"
          size="small"
          disabled={busy}
          icon={<RiUserUnfollowLine />}
          onClick={() => select({ member, action: 'remove' })}
        />
      </TooltipTrigger>
      <TooltipContent>Remove from organization</TooltipContent>
    </Tooltip>
  );
}

export function MemberConfirmation({
  change,
  self,
  organization,
  roles,
  close,
  save,
  busy,
}: {
  change: MemberChange;
  self: boolean;
  organization: Organization;
  roles: Role[];
  close: () => void;
  save: (action: OrganizationAction) => void;
  busy: boolean;
}) {
  const { action, member } = change;
  const { clerkUserId: userId, email } = member;
  if (!userId) return null;
  const after = roles.find((r) => r.id === member.roleAfterDemotion);
  const label = {
    remove: 'Remove member',
    demote: self ? 'Give up admin access' : 'Remove admin access',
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
      autoClose={false}
      isLoading={busy}
      className="w-full max-w-md [overflow-wrap:anywhere]"
      title={label + '?'}
      description={
        self
          ? `Only another admin can restore your admin access. ${
              after
                ? `You’ll have the ${after.name} role across all environments.`
                : 'You’ll lose access to apps and data until another admin assigns you a role.'
            }`
          : details[action]
      }
      cancelButtonLabel="Cancel"
      confirmButtonLabel={label}
      confirmButtonKind={action === 'promote' ? 'primary' : 'danger'}
      onClose={() => {
        if (!busy) close();
      }}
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
