import { useUser } from '@clerk/tanstack-react-start';
import { Button } from '@inngest/components/Button';
import { AlertModal } from '@inngest/components/Modal';
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@inngest/components/Tooltip';

import type {
  Member,
  MemberChange,
  Organization,
  OrganizationAction,
} from './useOrganizationActions';
import type { Role } from './RoleEditor';

export function MemberActions({
  member,
  self,
  busy,
  select,
}: {
  member: Member;
  self: boolean;
  busy: boolean;
  select: (change: MemberChange) => void;
}) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <Button
          aria-label={self ? 'Leave organization' : 'Remove ' + member.email}
          kind={self ? 'danger' : 'secondary'}
          appearance={self ? 'ghost' : 'outlined'}
          size="small"
          disabled={busy}
          label={self ? 'Leave' : 'Remove'}
          onClick={() => select({ member, action: self ? 'leave' : 'remove' })}
        />
      </TooltipTrigger>
      <TooltipContent>
        {self ? 'Leave organization' : 'Remove from organization'}
      </TooltipContent>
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
  const { user } = useUser();
  const { action, member } = change;
  const { clerkUserId: userId, email } = member;
  const after =
    change.action === 'demote'
      ? roles.find((r) => r.id === change.role)
      : undefined;
  if (!userId || (action === 'demote' && !after)) return null;
  const label = {
    leave: 'Leave organization',
    remove: 'Remove member',
    demote: self ? 'Give up admin access' : 'Remove admin access',
    promote: 'Make admin',
  }[action];
  const details = {
    leave:
      'You’ll lose access to all environments. An admin will need to invite you back.',
    remove: `${email} will lose access to this organization and all its environments.`,
    promote: `${email} will have full access to all environments, including production, and can manage members and roles.`,
    demote: self
      ? `You’ll have the ${after?.name} role across all environments. Only another admin can restore your admin access.`
      : `${email} will have the ${after?.name} role across all environments.`,
  };
  const run = async () => {
    if (action === 'leave') {
      if (user?.id !== userId) throw new Error('Session changed.');
      return user.leaveOrganization(organization.id);
    }
    if (action === 'remove') return organization.removeMember(userId);
    return organization.updateMember({ userId, role: 'org:admin' });
  };
  return (
    <AlertModal
      isOpen
      autoClose={false}
      isLoading={busy}
      className="w-full max-w-md [overflow-wrap:anywhere]"
      title={label + '?'}
      description={details[action]}
      cancelButtonLabel="Cancel"
      confirmButtonLabel={label}
      confirmButtonKind={action === 'promote' ? 'primary' : 'danger'}
      onClose={() => {
        if (!busy) close();
      }}
      onSubmit={() => {
        const sync = { ...change, userId, email };
        save(action === 'demote' ? { sync } : { sync, run });
      }}
    />
  );
}
