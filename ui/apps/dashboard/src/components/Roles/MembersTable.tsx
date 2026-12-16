import { memo, useState } from 'react';
import { Input } from '@inngest/components/Forms/Input';
import { Pill } from '@inngest/components/Pill';
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@inngest/components/Tooltip';

import { DirectoryAvatar } from './DirectoryAvatar';
import { MemberActions } from './MemberActions';
import { RoleSelect } from './RoleSelect';
import type { Change, Role } from './RoleEditor';
import type { Member, MemberChange } from './useOrganizationActions';

const joinedDate = new Intl.DateTimeFormat('en-US', {
  dateStyle: 'medium',
  timeZone: 'UTC',
});

function initials(name: string) {
  const parts = name.split(/\s+/);
  const first = Array.from(parts[0])[0] ?? '';
  return parts.length > 1
    ? first + Array.from(parts[parts.length - 1])[0]
    : first;
}

export function hasOtherAdmin(members: Member[], userId: string) {
  return members.some(
    (member) =>
      member.role === 'org:admin' &&
      !!member.clerkUserId &&
      member.clerkUserId !== userId,
  );
}

export const MembersTable = memo(function MembersTable({
  members,
  roles,
  busy,
  userId,
  save,
  setConfirmation,
}: {
  members: Member[];
  roles: Role[];
  busy: boolean;
  userId: string;
  save: (change: Change) => void;
  setConfirmation: (change: MemberChange) => void;
}) {
  const [filter, setFilter] = useState('');
  const [roleFilter, setRoleFilter] = useState('all');
  const canStepDown = hasOtherAdmin(members, userId);
  const search = filter.trim().toLowerCase();
  const roleOptions = [{ id: 'all', name: 'All roles' }, ...roles];
  if (members.some((m) => !m.role))
    roleOptions.push({ id: '', name: 'Needs assignment' });
  const roleId = roleOptions.some((r) => r.id === roleFilter)
    ? roleFilter
    : 'all';
  const ordered = [...members].sort(
    (a, b) =>
      Number(b.clerkUserId === userId) - Number(a.clerkUserId === userId),
  );
  const visibleMembers = ordered
    .map((member, index) => ({ member, index }))
    .filter(
      ({ member: m }) =>
        (roleId === 'all' || m.role === roleId) &&
        (m.email.toLowerCase().includes(search) ||
          m.name?.toLowerCase().includes(search)),
    );
  return (
    <section className="flex flex-col gap-6">
      <div className="grid gap-3 sm:grid-cols-[minmax(0,440px)_180px]">
        <Input
          type="search"
          name="memberFilter"
          aria-label="Find a member"
          placeholder="Search by name or email"
          value={filter}
          onChange={(event) => setFilter(event.target.value)}
        />
        <RoleSelect
          roles={roleOptions}
          label="Filter by role"
          placeholder="All roles"
          value={roleId}
          onChange={setRoleFilter}
        />
      </div>
      <div className="bg-canvasSubtle rounded-lg px-0.5 pb-0.5 max-md:pt-0.5">
        <table
          aria-label="Members"
          className="w-full table-fixed text-left text-sm max-md:block"
        >
          <thead className="text-muted max-md:sr-only [&_th]:h-[42px] [&_th]:px-4 [&_th]:font-normal">
            <tr>
              <th className="w-[38%] lg:w-5/12">User</th>
              <th className="w-[29%]">Role</th>
              <th>Joined</th>
              <th className="w-24 text-right lg:w-28">Actions</th>
            </tr>
          </thead>
          <tbody className="bg-canvasBase divide-light divide-y rounded-md outline outline-1 outline-subtle max-md:block">
            {visibleMembers.map(({ member, index }) => {
              const self = member.clerkUserId === userId;
              const locked =
                self && (!canStepDown || member.role !== 'org:admin');
              const disabled =
                locked ||
                member.role === 'unknown' ||
                (!member.clerkUserId && member.role === 'org:admin');
              const name =
                member.name?.trim() === member.email
                  ? undefined
                  : member.name?.trim();
              const date = member.joined.slice(0, 10);
              const joined = Date.parse(date);
              const picker = (
                <RoleSelect
                  roles={
                    member.clerkUserId || member.role === 'org:admin'
                      ? roles
                      : roles.filter((r) => r.id !== 'org:admin')
                  }
                  label={'Role for ' + member.email}
                  placeholder={
                    member.role ? 'Unknown role' : 'Needs assignment'
                  }
                  value={member.role}
                  disabled={busy || disabled}
                  onChange={(role) => {
                    if (role === 'org:admin' || member.role === 'org:admin') {
                      setConfirmation(
                        role === 'org:admin'
                          ? { member, action: 'promote' }
                          : { member, action: 'demote', role },
                      );
                      return;
                    }
                    save({
                      method: 'PUT',
                      path: 'members/' + member.id,
                      body: { role, joined: member.joined },
                    });
                  }}
                />
              );
              return (
                <tr
                  key={member.id}
                  className="max-md:grid max-md:grid-cols-[minmax(0,1fr)_auto] max-md:items-center max-md:gap-3 max-md:p-3 md:h-16"
                >
                  <td className="min-w-0 max-md:col-span-2 md:py-2 md:pl-3 md:pr-4">
                    <div className="flex items-center gap-4">
                      <DirectoryAvatar index={index}>
                        {initials(name || member.email)}
                      </DirectoryAvatar>
                      <div className="min-w-0 [overflow-wrap:anywhere]">
                        <div className="text-basis flex flex-wrap items-center gap-1 font-medium">
                          <span>{name || member.email}</span>
                          {self && <Pill>You</Pill>}
                        </div>
                        {name && (
                          <p className="text-muted text-xs">{member.email}</p>
                        )}
                      </div>
                    </div>
                  </td>
                  <td className="min-w-0 md:px-4">
                    <div className="md:max-w-[190px]">
                      {locked && member.role === 'org:admin' ? (
                        <Tooltip>
                          <TooltipTrigger asChild>
                            <span
                              tabIndex={0}
                              className="block"
                              role="group"
                              aria-label="Why is my role locked?"
                            >
                              {picker}
                            </span>
                          </TooltipTrigger>
                          <TooltipContent>
                            Make another member an admin before giving up admin
                            access or leaving.
                          </TooltipContent>
                        </Tooltip>
                      ) : (
                        picker
                      )}
                    </div>
                  </td>
                  <td className="text-muted max-md:col-span-2 max-md:row-start-2 max-md:pl-12 max-md:text-xs md:px-4">
                    <span className="md:hidden">Joined </span>
                    {Number.isFinite(joined) ? (
                      <time dateTime={date}>{joinedDate.format(joined)}</time>
                    ) : (
                      '—'
                    )}
                  </td>
                  <td className="md:px-4">
                    {member.clerkUserId && member.role !== 'unknown' && (
                      <div className="flex justify-end">
                        <MemberActions
                          self={self}
                          member={member}
                          busy={busy || locked}
                          select={setConfirmation}
                        />
                      </div>
                    )}
                  </td>
                </tr>
              );
            })}
            {!visibleMembers.length && (
              <tr>
                <td colSpan={4} className="text-muted p-6 text-center">
                  {members.length
                    ? 'No members match these filters.'
                    : 'No members yet.'}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
    </section>
  );
});
