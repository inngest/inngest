import { useState } from 'react';
import { useAuth } from '@clerk/tanstack-react-start';
import { Alert } from '@inngest/components/Alert';
import { Button } from '@inngest/components/Button';
import { Input } from '@inngest/components/Forms/Input';
import { Search } from '@inngest/components/Forms/Search';
import { Pill } from '@inngest/components/Pill';
import { Select } from '@inngest/components/Select/Select';
import { Table } from '@inngest/components/Table';
import { cn } from '@inngest/components/utils/classNames';
import { RiAddLine, RiLockLine, RiUserAddLine } from '@remixicon/react';
import { useMutation, useQuery } from '@tanstack/react-query';

import type { PermissionGroup } from '@/components/OAuth/PermissionPicker';
import { SettingsPanel } from '@/components/Settings/SettingsPanel';
import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';

import { isBuiltIn, RoleEditor, type Role, type Change } from './RoleEditor';

type Member = { id: string; joined: string; email: string; role: string };
type Invitation = {
  id: string;
  role: string;
  email: string;
  confirmed: boolean;
};
type Directory = {
  invitations: Invitation[];
  enabled: boolean;
  roles: Role[];
  members: Member[];
  groups: PermissionGroup[];
};
const endpoint = '/dashboard/roles/';
const directoryTable =
  'border-subtle rounded-md border [&_table]:table-fixed max-sm:[&_td]:px-2 max-sm:[&_th]:px-2';

type RoleSettingsProps = { onManageMembers: () => void };

export function RoleSettings({ onManageMembers }: RoleSettingsProps) {
  const { orgId, userId, orgRole, isLoaded } = useAuth();
  if (!isLoaded) return null;
  if (!orgId || !userId || orgRole !== 'org:admin') {
    return (
      <p className="text-muted p-6">
        Only organization admins can manage roles.
      </p>
    );
  }
  return (
    <DirectoryEditor
      key={orgId + userId}
      orgId={orgId}
      userId={userId}
      onManageMembers={onManageMembers}
    />
  );
}

function panelTitle(panel: Role | 'invite') {
  if (panel === 'invite') return 'Invite member';
  if (isBuiltIn(panel.id)) return panel.name;
  return panel.id ? 'Edit role' : 'Create role';
}

function DirectoryEditor({
  orgId,
  userId,
  onManageMembers,
}: RoleSettingsProps & { orgId: string; userId: string }) {
  const request = useInngestAPIFetch();
  const [panel, setPanel] = useState<Role | 'invite'>();
  const [filter, setFilter] = useState('');
  const directory = useQuery({
    queryKey: ['dashboardRoles', orgId, userId],
    queryFn: async ({ signal }): Promise<Directory> => {
      const response = await request(endpoint, { signal });
      if (!response.ok)
        throw new Error(
          'Could not load roles. Check your admin access and try again.',
        );
      return response.json();
    },
    retry: false,
    gcTime: 0,
  });
  const change = useMutation({
    mutationFn: async ({ method, path, body }: Change) => {
      const response = await request(endpoint + path, {
        method,
        headers: { 'Content-Type': 'application/json' },
        body: body ? JSON.stringify(body) : undefined,
      });
      if (!response.ok)
        throw new Error(
          (await response.text()).trim() || 'Could not save the change.',
        );
    },
    onError: () => directory.refetch(),
    onSuccess: async () => {
      setPanel(undefined);
      await directory.refetch();
    },
  });
  if (directory.error)
    return <Alert severity="error">{directory.error.message}</Alert>;
  if (!directory.data)
    return <p className="text-muted p-6">Loading members…</p>;

  const { roles, groups, members, invitations, enabled } = directory.data;
  const busy = change.isPending;
  const assignable = roles.filter((role) => role.id !== 'org:admin');
  const search = filter.trim().toLowerCase();
  const visibleMembers = members.filter((m) =>
    m.email.toLowerCase().includes(search),
  );
  const edit = (next?: Role | 'invite') => {
    change.reset();
    setPanel(next);
  };
  const error = change.error && (
    <Alert severity="error">{change.error.message}</Alert>
  );

  return (
    <div className="mx-auto flex w-full max-w-[900px] flex-col gap-8 py-8 sm:gap-10 sm:px-4 sm:py-12">
      <header className="flex flex-col gap-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h1 className="text-basis text-lg font-medium sm:text-xl">
            Members and roles
          </h1>
          <div className="flex flex-wrap items-center gap-2">
            <Button
              kind="secondary"
              appearance="outlined"
              label="Manage admins and remove members"
              disabled={busy}
              onClick={onManageMembers}
            />
            <Button
              label="Invite member"
              icon={<RiUserAddLine />}
              iconSide="left"
              disabled={busy}
              onClick={() => edit('invite')}
            />
          </div>
        </div>
        <p className="text-subtle text-sm">
          Each member has one role. Changes apply immediately to all
          environments, including production.
        </p>
        {enabled && members.some((m) => !m.role) && (
          <Alert severity="info">
            Members marked “Needs assignment” can sign in. Assign a role to give
            them access to your apps and data.
          </Alert>
        )}
        {!enabled && (
          <p className="text-subtle text-sm">
            After you first assign or invite someone to a custom role, new
            members will need an explicit role. Other members keep their access.
          </p>
        )}
      </header>
      {!panel && error}
      <section className="flex flex-col gap-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <SectionTitle title="Members" count={members.length} />
          <div className="w-full sm:w-60">
            <Search
              name="memberFilter"
              aria-label="Find a member"
              placeholder="Search by email"
              inngestSize="base"
              value={filter}
              onUpdate={setFilter}
            />
          </div>
        </div>
        <div
          className={cn(
            directoryTable,
            '[&_th:last-child]:w-[46%] sm:[&_th:last-child]:w-56 [&_th:last-child]:pl-7 max-sm:[&_th:last-child]:pl-5',
          )}
        >
          <Table<Member>
            data={visibleMembers}
            blankState={
              search ? 'No members match this search.' : 'No members yet.'
            }
            cellClassName="py-2.5 text-sm"
            columns={[
              {
                accessorKey: 'email',
                header: 'Email address',
                cell: ({ row }) => (
                  <div className="flex items-center gap-3">
                    <span
                      aria-hidden="true"
                      className="bg-canvasMuted text-subtle hidden h-7 w-7 shrink-0 items-center justify-center rounded-full text-xs font-medium uppercase sm:flex"
                    >
                      {row.original.email[0]}
                    </span>
                    <span className="text-basis [overflow-wrap:anywhere]">
                      {row.original.email}
                    </span>
                  </div>
                ),
              },
              {
                id: 'role',
                header: 'Role',
                cell: ({ row: { original: member } }) =>
                  member.role === 'org:admin' || member.role === 'unknown' ? (
                    <span className="text-subtle flex h-8 items-center gap-2 px-3">
                      {member.role === 'org:admin' ? 'Admin' : 'Unknown role'}
                      <RiLockLine
                        className="text-muted h-3.5 w-3.5 shrink-0"
                        aria-hidden="true"
                      />
                    </span>
                  ) : (
                    <RoleSelect
                      roles={assignable}
                      label={'Role for ' + member.email}
                      placeholder="Needs assignment"
                      value={member.role}
                      disabled={busy}
                      onChange={(role) =>
                        change.mutate({
                          method: 'PUT',
                          path: 'members/' + member.id,
                          body: { role, joined: member.joined },
                        })
                      }
                    />
                  ),
              },
            ]}
          />
        </div>
      </section>
      {invitations.length > 0 && (
        <section className="flex flex-col gap-4">
          <SectionTitle
            title="Pending invitations"
            count={invitations.length}
          />
          <div
            className={cn(
              directoryTable,
              'overflow-hidden [&_th:last-child]:w-20 sm:[&_th:last-child]:w-28 [&_th:nth-child(2)]:w-20 sm:[&_th:nth-child(2)]:w-48',
            )}
          >
            <Table<Invitation>
              data={invitations}
              cellClassName="py-3 text-sm [overflow-wrap:anywhere]"
              columns={[
                {
                  accessorKey: 'email',
                  header: 'Email',
                  cell: ({ row: { original: invite } }) => (
                    <>
                      {invite.email}
                      {!invite.confirmed && (
                        <p className="text-muted text-xs">
                          Delivery unconfirmed. Revoke before inviting again.
                        </p>
                      )}
                    </>
                  ),
                },
                {
                  id: 'role',
                  header: 'Role',
                  cell: ({ row }) =>
                    roles.find((role) => role.id === row.original.role)?.name ??
                    'Unknown role',
                },
                {
                  id: 'action',
                  header: () => <span className="sr-only">Actions</span>,
                  cell: ({ row: { original: invite } }) => (
                    <div className="flex justify-end">
                      <Button
                        label="Revoke"
                        aria-label={'Revoke invitation for ' + invite.email}
                        kind="secondary"
                        appearance="outlined"
                        size="small"
                        disabled={busy}
                        onClick={() =>
                          change.mutate({
                            method: 'DELETE',
                            path: 'invitations/' + invite.id,
                          })
                        }
                      />
                    </div>
                  ),
                },
              ]}
            />
          </div>
        </section>
      )}
      <section className="flex flex-col gap-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <SectionTitle title="Roles" count={roles.length} />
          <Button
            label="Create role"
            icon={<RiAddLine />}
            iconSide="left"
            kind="secondary"
            appearance="outlined"
            disabled={busy}
            onClick={() => edit({ id: '', name: '', grants: [] })}
          />
        </div>
        <div
          className={cn(
            directoryTable,
            'overflow-hidden [&_th:last-child]:w-24 [&_th:nth-child(2)]:w-24 sm:[&_th:nth-child(2)]:w-40 sm:[&_th:nth-child(3)]:w-32 max-sm:[&_tr>*:nth-child(3)]:hidden',
          )}
        >
          <Table<Role>
            data={roles}
            cellClassName="py-3 text-sm"
            columns={[
              {
                accessorKey: 'name',
                header: 'Role name',
                cell: ({ row }) => (
                  <span className="text-basis font-medium [overflow-wrap:anywhere]">
                    {row.original.name}
                  </span>
                ),
              },
              {
                id: 'type',
                header: 'Type',
                cell: ({ row }) =>
                  isBuiltIn(row.original.id) ? (
                    <Pill appearance="outlined">Built-in</Pill>
                  ) : (
                    <Pill kind="primary" appearance="outlined">
                      Custom
                    </Pill>
                  ),
              },
              {
                id: 'members',
                header: 'Members',
                cell: ({ row }) =>
                  members.filter((m) => m.role === row.original.id).length,
              },
              {
                id: 'action',
                header: () => <span className="sr-only">Actions</span>,
                cell: ({ row: { original: role } }) => {
                  const action = isBuiltIn(role.id) ? 'View' : 'Edit';
                  return (
                    <div className="flex justify-end">
                      <Button
                        label={action}
                        aria-label={action + ' ' + role.name + ' role'}
                        className="w-16"
                        kind="secondary"
                        appearance="outlined"
                        disabled={busy}
                        size="small"
                        onClick={() => edit(role)}
                      />
                    </div>
                  );
                },
              },
            ]}
          />
        </div>
      </section>
      {panel && (
        <SettingsPanel
          title={panelTitle(panel)}
          closeLabel={
            panel === 'invite' ? 'Close invitation panel' : 'Close role panel'
          }
          saving={busy}
          onClose={() => edit()}
        >
          {panel === 'invite' ? (
            <InviteMember
              roles={assignable}
              busy={busy}
              close={() => edit()}
              save={change.mutate}
            />
          ) : (
            <RoleEditor
              role={panel}
              groups={groups}
              busy={busy}
              assigned={[...members, ...invitations].filter(
                (m) => panel.id && m.role === panel.id,
              )}
              close={() => edit()}
              save={change.mutate}
            />
          )}
          {error && <div className="mt-4">{error}</div>}
        </SettingsPanel>
      )}
    </div>
  );
}

function SectionTitle({ title, count }: { title: string; count: number }) {
  return (
    <h2 className="text-basis flex items-center gap-2 font-medium">
      {title}
      <Pill appearance="outlined">{count}</Pill>
    </h2>
  );
}

function RoleSelect({
  roles,
  label,
  value,
  placeholder,
  disabled,
  onChange,
}: {
  roles: Role[];
  label: string;
  value: string;
  placeholder: string;
  disabled: boolean;
  onChange: (role: string) => void;
}) {
  const selected = roles.find((role) => role.id === value);
  return (
    <Select
      label={label}
      isLabelVisible={false}
      value={selected ?? null}
      disabled={disabled}
      onChange={(option) => {
        if (option.id !== value) onChange(option.id);
      }}
    >
      <Select.Button className="h-[30px] gap-2 px-3 [&>svg]:shrink-0">
        <span
          className="min-w-0 truncate"
          title={selected?.name ?? placeholder}
        >
          {selected?.name ?? placeholder}
        </span>
      </Select.Button>
      <Select.Options className="right-0 w-full min-w-48 [&>div]:max-h-56 [&>div]:overflow-y-auto">
        {roles.map((role) => (
          <Select.Option key={role.id} option={role}>
            <span className="block whitespace-normal [overflow-wrap:anywhere]">
              {role.name}
            </span>
          </Select.Option>
        ))}
      </Select.Options>
    </Select>
  );
}

function InviteMember({
  roles,
  busy,
  close,
  save,
}: {
  roles: Role[];
  busy: boolean;
  close: () => void;
  save: (change: Change) => void;
}) {
  const [email, setEmail] = useState('');
  const [role, setRole] = useState('');
  const ready = !busy && !!email.trim() && roles.some((r) => r.id === role);

  return (
    <form
      className="flex flex-col gap-6"
      onSubmit={(e) => {
        e.preventDefault();
        if (ready)
          save({
            method: 'POST',
            path: 'invitations',
            body: { email: email.trim(), role },
          });
      }}
    >
      <Input
        label="Email address"
        name="email"
        id="email"
        type="email"
        required
        placeholder="teammate@example.com"
        value={email}
        disabled={busy}
        onChange={(e) => setEmail(e.target.value)}
      />
      <div className="flex flex-col gap-1">
        <span className="text-basis text-sm font-medium">Role</span>
        <RoleSelect
          label="Invitation role"
          roles={roles}
          value={role}
          placeholder="Choose a role"
          disabled={busy}
          onChange={setRole}
        />
        <p className="text-subtle mt-1 text-sm">
          This role applies to all environments, including production.
        </p>
      </div>
      <div className="border-subtle flex justify-end gap-2 border-t pt-4">
        <Button
          kind="secondary"
          appearance="outlined"
          label="Cancel"
          disabled={busy}
          onClick={close}
        />
        <Button type="submit" label="Send invitation" disabled={!ready} />
      </div>
    </form>
  );
}
