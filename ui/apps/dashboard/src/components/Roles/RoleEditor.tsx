import { useState } from 'react';
import { Button } from '@inngest/components/Button';
import { Input } from '@inngest/components/Forms/Input';

import {
  PermissionPicker,
  type PermissionGroup,
} from '@/components/OAuth/PermissionPicker';
import {
  requestedPermissionLevels,
  selectedPermissionGrants,
} from '@/components/OAuth/permissionSelection';
import { PermissionSummary } from '@/components/Settings/PermissionSummary';

export type Role = { id: string; name: string; grants: string[] };
export type Change = {
  method: 'PUT' | 'POST' | 'DELETE';
  path: string;
  body?: object;
};

export const isBuiltIn = (id: string) =>
  id === 'org:admin' || id === 'org:member';

type EditorProps = {
  role: Role;
  groups: PermissionGroup[];
  busy: boolean;
  assigned: Array<{ email: string }>;
  restoredFor: Array<{ email: string }>;
  close: () => void;
  save: (change: Change) => void;
};

export function RoleEditor({
  role,
  groups,
  busy,
  assigned,
  restoredFor,
  close,
  save,
}: EditorProps) {
  const [name, setName] = useState(role.name);
  const [levels, setLevels] = useState(() =>
    requestedPermissionLevels({ groups, scopes: role.grants }),
  );
  const [deleting, setDeleting] = useState(false);
  if (isBuiltIn(role.id)) {
    return (
      <div className="flex flex-col gap-6">
        <p className="text-subtle text-sm">
          This built-in role has fixed permissions.
        </p>
        <PermissionSummary permissions={role.grants} />
      </div>
    );
  }

  const selected = Object.values(levels).filter(
    (level) => level !== 'none',
  ).length;

  return (
    <div className="flex flex-col gap-6">
      <Input
        label="Role name"
        name="roleName"
        id="roleName"
        value={name}
        maxLength={64}
        onChange={(e) => setName(e.target.value)}
        disabled={busy}
      />
      <section className="flex flex-col gap-3 max-sm:[&_td]:px-1.5 max-sm:[&_th]:px-1.5 max-sm:[&_td]:[overflow-wrap:anywhere]">
        <div className="flex items-center justify-between gap-2">
          <h3 className="text-basis text-sm font-medium">Permissions</h3>
          <span className="text-muted text-right text-xs">
            {selected} of {groups.length} resources selected
          </span>
        </div>
        <p className="text-subtle text-sm">
          Everyone can open the dashboard and choose an environment. Run access
          includes payloads and traces. Custom roles can’t view keys or manage
          roles.
        </p>
        <PermissionPicker
          groups={groups}
          levels={levels}
          onChange={setLevels}
          disabled={busy}
        />
      </section>
      {assigned.length > 0 && (
        <p className="text-subtle text-sm [overflow-wrap:anywhere]">
          Saving changes affects {assigned.map((m) => m.email).join(', ')}.
          Reassign members and revoke pending invitations before deleting this
          role.
        </p>
      )}
      {restoredFor.length > 0 && (
        <p className="text-subtle text-sm [overflow-wrap:anywhere]">
          {restoredFor.map((m) => m.email).join(', ')} will return to this role
          if they lose admin access outside the dashboard. This role can’t be
          deleted while reserved for an admin.
        </p>
      )}
      <div className="border-subtle flex flex-wrap items-center justify-end gap-2 border-t pt-4">
        {role.id && assigned.length === 0 && restoredFor.length === 0 && (
          <Button
            className="mr-auto"
            kind="danger"
            appearance="outlined"
            disabled={busy}
            label={deleting ? 'Confirm deletion' : 'Delete role'}
            onClick={() =>
              deleting
                ? save({ method: 'DELETE', path: role.id })
                : setDeleting(true)
            }
          />
        )}
        <Button
          kind="secondary"
          appearance="outlined"
          label="Cancel"
          onClick={close}
          disabled={busy}
        />
        <Button
          label={role.id ? 'Save changes' : 'Save role'}
          disabled={!name.trim() || busy}
          onClick={() =>
            save({
              method: role.id ? 'PUT' : 'POST',
              path: role.id,
              body: {
                name: name.trim(),
                grants: selectedPermissionGrants(groups, levels),
              },
            })
          }
        />
      </div>
    </div>
  );
}
