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

import { describeAdditions, describeRoleGroup } from './rolePermissions';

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
  close: () => void;
  save: (change: Change) => void;
};

export function RoleEditor({
  role,
  groups,
  busy,
  assigned,
  close,
  save,
}: EditorProps) {
  const [name, setName] = useState(role.name);
  const [levels, setLevels] = useState(() =>
    requestedPermissionLevels({ groups, scopes: role.grants }),
  );
  const [deleting, setDeleting] = useState(false);
  const [acceptAdditions, setAcceptAdditions] = useState(false);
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

  const original = requestedPermissionLevels({ groups, scopes: role.grants });
  const changed = groups.some(
    ({ resource }) =>
      (original[resource] ?? 'none') !== (levels[resource] ?? 'none'),
  );
  const additions = selectedPermissionGrants(groups, original).filter(
    (id) => !role.grants.includes(id),
  );
  const next = selectedPermissionGrants(groups, levels);
  const expanded = additions.filter((id) => next.includes(id));
  const keepGrants = Boolean(role.id) && !changed && !acceptAdditions;
  const needsReads =
    !keepGrants &&
    next.some((id) => id.startsWith('insights:')) &&
    (!next.includes('events:read:get') ||
      !next.includes('runs:read:get_trace') ||
      !next.includes('runs:read:get'));
  const needsConfirmation = changed && expanded.length > 0 && !acceptAdditions;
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
          Everyone can open the dashboard and choose an environment. Custom
          roles can’t view keys or manage roles. Write includes read access.
        </p>
        {needsReads && (
          <p role="alert" className="text-error text-sm">
            Select Read or Write for both Events and Runs to use Insights.
          </p>
        )}
        {expanded.length > 0 && (
          <div className="text-subtle text-sm">
            <p>
              This role has fewer permissions than the levels shown below.
              Renaming it keeps its current access.
            </p>
            <label className="mt-2 flex items-start gap-2">
              <input
                type="checkbox"
                checked={acceptAdditions}
                disabled={busy}
                onChange={(e) => setAcceptAdditions(e.target.checked)}
              />
              <span className="break-words">
                Also allow members to {describeAdditions(expanded)}.
              </span>
            </label>
          </div>
        )}
        <PermissionPicker
          groups={groups}
          describe={
            groups.some((g) => g.resource === 'replays')
              ? undefined
              : describeRoleGroup
          }
          levels={levels}
          onChange={(nextLevels) => {
            setLevels(nextLevels);
            setAcceptAdditions(false);
          }}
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
      <div className="border-subtle flex flex-wrap items-center justify-end gap-2 border-t pt-4">
        {role.id && assigned.length === 0 && (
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
          disabled={!name.trim() || busy || needsReads || needsConfirmation}
          onClick={() =>
            save({
              method: role.id ? 'PUT' : 'POST',
              path: role.id,
              body: {
                name: name.trim(),
                grants: keepGrants ? role.grants : next,
              },
            })
          }
        />
      </div>
    </div>
  );
}
