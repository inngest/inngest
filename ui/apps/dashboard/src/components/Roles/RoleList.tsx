import { Button } from '@inngest/components/Button';
import { RiUserLine } from '@remixicon/react';

import type { PermissionGroup } from '@/components/OAuth/PermissionPicker';
import { permissionResourceCopy } from '@/components/OAuth/permissionResourceCopy';
import {
  requestedPermissionLevels,
  selectedPermissionGrants,
} from '@/components/OAuth/permissionSelection';

import { DirectoryAvatar } from './DirectoryAvatar';
import { isBuiltIn, type Role } from './RoleEditor';
import type { Member } from './useOrganizationActions';

const list = new Intl.ListFormat('en');

function description(role: Role, groups: PermissionGroup[]) {
  if (role.id === 'org:admin')
    return 'Full access to the organization, including member and role management.';
  if (role.id === 'org:member')
    return 'Standard access for teammates, including running functions and sending events.';

  const levels = requestedPermissionLevels({ groups, scopes: role.grants });
  if (
    selectedPermissionGrants(groups, levels).some(
      (id) => !role.grants.includes(id),
    )
  ) {
    return 'This role has partial access. Open it to review permissions.';
  }
  const resources = (level: 'read' | 'write') =>
    groups
      .filter((g) => levels[g.resource] === level)
      .map((g) => permissionResourceCopy(g.resource).label.toLowerCase());
  const read = resources('read');
  const write = resources('write');
  if (!read.length && !write.length) return 'No resource permissions.';
  if (!write.length) {
    return read.length === groups.length
      ? 'View all available resources without making changes.'
      : `View ${list.format(read)}.`;
  }
  const manage = `Manage ${list.format(write)}`;
  if (!read.length) return manage + '.';
  const other =
    read.length + write.length === groups.length
      ? 'all other available resources'
      : list.format(read);
  return `${manage} and view ${other}.`;
}

export function RoleList({
  roles,
  groups,
  members,
  busy,
  edit,
}: {
  roles: Role[];
  groups: PermissionGroup[];
  members: Member[];
  busy: boolean;
  edit: (role: Role) => void;
}) {
  const counts = new Map<string, number>();
  for (const { role } of members) counts.set(role, (counts.get(role) ?? 0) + 1);
  return (
    <div className="flex flex-col gap-9 pt-1">
      {[
        { title: 'Preset roles', preset: true },
        { title: 'Custom roles', preset: false },
      ].map(({ title, preset }) => {
        const items = roles.filter((role) => isBuiltIn(role.id) === preset);
        const action = preset ? 'View' : 'Edit';
        return (
          <section key={title}>
            <h2 className="text-muted mb-3 text-xs font-medium uppercase tracking-wide">
              {title}
            </h2>
            {items.length === 0 ? (
              <p className="text-muted text-sm">No custom roles yet.</p>
            ) : (
              <ul className="border-subtle divide-light divide-y rounded-md border">
                {items.map((role, i) => {
                  const count = counts.get(role.id) ?? 0;
                  return (
                    <li
                      key={role.id}
                      className="grid min-h-16 grid-cols-[1fr_auto] items-center gap-x-4 gap-y-1 py-3 pl-3 pr-4 text-sm sm:grid-cols-[minmax(0,1fr)_19%_4rem]"
                    >
                      <div className="flex min-w-0 items-center gap-4">
                        <DirectoryAvatar index={preset ? i : i + 2}>
                          <RiUserLine size={16} />
                        </DirectoryAvatar>
                        <div className="min-w-0 [overflow-wrap:anywhere]">
                          <h3 className="text-basis font-medium">
                            {role.name}
                          </h3>
                          <p className="text-muted text-xs">
                            {description(role, groups)}
                          </p>
                        </div>
                      </div>
                      <span className="text-muted pl-12 text-xs sm:pl-0 sm:text-sm">
                        {count} {count === 1 ? 'member' : 'members'}
                      </span>
                      <Button
                        label={action}
                        aria-label={action + ' ' + role.name + ' role'}
                        className="col-start-2 row-span-2 row-start-1 justify-self-end sm:col-start-3 sm:row-span-1"
                        kind="secondary"
                        appearance="outlined"
                        disabled={busy}
                        size="small"
                        onClick={() => edit(role)}
                      />
                    </li>
                  );
                })}
              </ul>
            )}
          </section>
        );
      })}
    </div>
  );
}
