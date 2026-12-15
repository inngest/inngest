import { memo, useState } from 'react';
import { useAuth, useOrganization } from '@clerk/tanstack-react-start';
import { Alert } from '@inngest/components/Alert';
import { Button } from '@inngest/components/Button';
import { Input } from '@inngest/components/Forms/Input';
import { Search } from '@inngest/components/Forms/Search';
import { Pill } from '@inngest/components/Pill';
import { Select } from '@inngest/components/Select/Select';
import { Table } from '@inngest/components/Table';
import {
  Tooltip,
  TooltipContent,
  TooltipTrigger,
} from '@inngest/components/Tooltip';
import { cn } from '@inngest/components/utils/classNames';
import { RiAddLine, RiLockLine, RiUserAddLine } from '@remixicon/react';
import { useMutation, useQuery } from '@tanstack/react-query';

import type { PermissionGroup } from '@/components/OAuth/PermissionPicker';
import { SettingsPanel } from '@/components/Settings/SettingsPanel';
import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';

import { isBuiltIn, RoleEditor, type Role, type Change } from './RoleEditor';
import { MemberActions, MemberConfirmation } from './MemberActions';
import {
  MembershipSyncError,
  useOrganizationActions,
  pendingInvitations,
  type Invitation,
  type Member,
  type MemberChange,
  type Organization,
  type OrganizationAction,
} from './useOrganizationActions';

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

type OwnSync = {
  userId: string;
  orgId: string;
  leaving: boolean;
  message: string;
  retry: () => Promise<void>;
};

export function RoleSettings() {
  const { orgId, userId, orgRole, isLoaded } = useAuth();
  const { organization, isLoaded: orgLoaded } = useOrganization();
  // Clerk can revoke admin access before we finish syncing our own change.
  const [pending, setPending] = useState<OwnSync>();
  const retry = useMutation({ mutationFn: (sync: OwnSync) => sync.retry() });
  if (!isLoaded || !orgLoaded) return null;
  if (
    pending &&
    pending.userId === userId &&
    (pending.leaving || pending.orgId === orgId)
  ) {
    return (
      <Alert severity="error">
        {pending.message}{' '}
        <button
          className="underline"
          disabled={retry.isPending}
          onClick={() => retry.mutate(pending)}
        >
          {retry.isPending ? 'Syncing…' : 'Retry sync'}
        </button>
      </Alert>
    );
  }
  if (
    !orgId ||
    organization?.id !== orgId ||
    !userId ||
    orgRole !== 'org:admin'
  ) {
    return (
      <p className="text-muted p-6">
        Only organization admins can manage roles. Ask an admin to change your
        access.
      </p>
    );
  }
  return (
    <DirectoryEditor
      key={orgId + userId}
      onOwnSyncError={setPending}
      organization={organization}
      userId={userId}
    />
  );
}

function panelTitle(panel: Role | 'invite') {
  if (panel === 'invite') return 'Invite member';
  if (isBuiltIn(panel.id)) return panel.name;
  return panel.id ? 'Edit role' : 'Create role';
}

function DirectoryEditor({
  onOwnSyncError,
  organization,
  userId,
}: {
  onOwnSyncError: (sync: OwnSync) => void;
  organization: Organization;
  userId: string;
}) {
  const orgId = organization.id;
  const request = useInngestAPIFetch();
  const [panel, setPanel] = useState<Role | 'invite'>();
  const [confirmation, setConfirmation] = useState<MemberChange>();
  const directory = useQuery({
    queryKey: ['dashboardRoles', orgId, userId],
    queryFn: async ({ signal }): Promise<Directory> => {
      const response = await request(endpoint, {
        signal: AbortSignal.any([signal, AbortSignal.timeout(10000)]),
      });
      if (!response.ok)
        throw new Error(
          response.status === 404
            ? 'Role management is unavailable for this organization. Refresh the page or try again later.'
            : 'Could not load roles. Check your admin access and try again.',
        );
      return response.json();
    },
    retry: false,
    gcTime: 0,
  });
  const actions = useOrganizationActions(
    organization,
    userId,
    directory.data,
    directory.refetch,
  );
  const change = useMutation({
    mutationFn: async (input: Change | OrganizationAction) => {
      if (!('method' in input)) return actions.apply(input);
      const { method, path, body } = input;
      const response = await request(endpoint + path, {
        method,
        headers: { 'Content-Type': 'application/json' },
        body: body ? JSON.stringify(body) : undefined,
        signal: AbortSignal.timeout(10000),
      });
      if (!response.ok)
        throw new Error(
          (await response.text()).trim() || 'Could not save the change.',
        );
    },
    onError: (error) => {
      if (!(error instanceof MembershipSyncError)) return;
      const sync = error.change;
      if (
        sync.userId !== userId ||
        (sync.action !== 'demote' && sync.action !== 'leave')
      )
        return;
      onOwnSyncError({
        userId,
        orgId,
        leaving: sync.action === 'leave',
        message: error.message,
        retry: () => actions.apply({ sync }),
      });
    },
    onSuccess: () => setPanel(undefined),
    onSettled: async (_, __, input) => {
      const refreshes: Promise<unknown>[] = [];
      if (!('method' in input)) {
        if (!input.sync)
          refreshes.push(directory.refetch(), actions.invitations.refetch());
        if (!input.sync || input.sync.action === 'accept')
          refreshes.push(actions.requests.refetch());
      } else {
        refreshes.push(directory.refetch());
        if (input.path.startsWith('invitations'))
          refreshes.push(actions.invitations.refetch());
      }
      await Promise.all(refreshes);
      setConfirmation(undefined);
    },
  });
  if (directory.error && !directory.data)
    return (
      <Alert severity="error">
        {directory.error.message}{' '}
        <button
          className="underline"
          disabled={directory.isFetching}
          onClick={() => directory.refetch()}
        >
          Retry
        </button>
      </Alert>
    );
  if (!directory.data)
    return <p className="text-muted p-6">Loading members…</p>;

  const { roles, groups, members, enabled } = directory.data;
  const invitations = pendingInvitations(
    directory.data.invitations,
    actions.invitations.data ?? [],
    enabled,
  );
  const requests = actions.requests.data ?? [];
  const busy = change.isPending;
  const edit = (next?: Role | 'invite') => {
    change.reset();
    setPanel(next);
  };
  const retry =
    change.error instanceof MembershipSyncError
      ? change.error.change
      : undefined;
  const error = change.error && (
    <Alert severity="error">
      {change.error.message}{' '}
      {retry && (
        <button
          className="underline"
          onClick={() => change.mutate({ sync: retry })}
        >
          Retry sync
        </button>
      )}
    </Alert>
  );

  return (
    <div className="mx-auto flex w-full max-w-[900px] flex-col gap-8 py-8 sm:gap-10 sm:px-4 sm:py-12">
      <header className="flex flex-col gap-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h1 className="text-basis text-lg font-medium sm:text-xl">
            Members and roles
          </h1>
          <Button
            label="Invite member"
            icon={<RiUserAddLine />}
            iconSide="left"
            disabled={busy}
            onClick={() => edit('invite')}
          />
        </div>
        <p className="text-subtle text-sm">
          Each member has one role across all environments, including
          production.
        </p>
        {enabled && members.some((m) => !m.role) && (
          <Alert severity="info">
            Members marked <strong>Needs assignment</strong> can sign in. Assign
            a role to give them access to your apps and data.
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
      {directory.error && !retry && (
        <Alert severity="warning">
          Could not refresh members.{' '}
          <button className="underline" onClick={() => directory.refetch()}>
            Retry
          </button>
        </Alert>
      )}
      {(actions.invitations.error || actions.requests.error) && (
        <Alert severity="warning">
          Some invitations or join requests could not be loaded.{' '}
          <button
            className="underline"
            onClick={() => {
              void actions.invitations.refetch();
              void actions.requests.refetch();
            }}
          >
            Retry
          </button>
        </Alert>
      )}
      <MembersTable
        members={members}
        roles={roles}
        busy={busy}
        userId={userId}
        save={change.mutate}
        setConfirmation={setConfirmation}
      />
      {requests.length > 0 && (
        <section className="flex flex-col gap-4">
          <SectionTitle title="Join requests" count={requests.length} />
          <p className="text-subtle text-sm">
            {enabled
              ? 'After accepting a request, assign a role in Members to grant access.'
              : 'Anyone you accept joins as a Member.'}
          </p>
          <div className="border-subtle divide-subtle divide-y rounded-md border">
            {requests.map((r) => (
              <div
                key={r.id}
                className="flex flex-wrap items-center justify-between gap-2 px-4 py-3 text-sm"
              >
                <span className="[overflow-wrap:anywhere]">
                  {r.publicUserData.identifier}
                </span>
                <div className="flex gap-2">
                  <Button
                    label="Decline"
                    kind="secondary"
                    appearance="outlined"
                    size="small"
                    disabled={busy}
                    aria-label={
                      'Decline request from ' + r.publicUserData.identifier
                    }
                    onClick={() => {
                      change.mutate({ run: () => r.reject() });
                    }}
                  />
                  <Button
                    label="Accept"
                    size="small"
                    disabled={busy}
                    aria-label={
                      'Accept request from ' + r.publicUserData.identifier
                    }
                    onClick={() => {
                      const { userId, identifier } = r.publicUserData;
                      change.mutate({
                        run: () => r.accept(),
                        sync: userId
                          ? { userId, email: identifier, action: 'accept' }
                          : undefined,
                      });
                    }}
                  />
                </div>
              </div>
            ))}
          </div>
        </section>
      )}
      {invitations.length > 0 && (
        <section className="flex flex-col gap-4">
          <SectionTitle
            title="Pending invitations"
            count={invitations.length}
          />
          <div
            className={cn(
              directoryTable,
              'overflow-hidden [&_th:last-child]:w-20 sm:[&_th:last-child]:w-28 [&_th:nth-child(2)]:w-20 sm:[&_th:nth-child(2)]:w-44 sm:[&_th:nth-child(2)]:pl-7 sm:[&_td:nth-child(2)]:pl-7',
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
                    row.original.role
                      ? roles.find((role) => role.id === row.original.role)
                          ?.name ?? 'Unknown role'
                      : 'Needs assignment',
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
                        onClick={() => {
                          if (invite.revoke) {
                            change.mutate({ run: invite.revoke });
                          } else {
                            change.mutate({
                              method: 'DELETE',
                              path: 'invitations/' + invite.id,
                            });
                          }
                        }}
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
      {confirmation &&
        (confirmation.member.clerkUserId !== userId ||
          hasOtherAdmin(members, userId)) &&
        members.some(
          (m) =>
            m.id === confirmation.member.id &&
            m.joined === confirmation.member.joined &&
            m.role === confirmation.member.role &&
            m.clerkUserId === confirmation.member.clerkUserId &&
            m.roleAfterDemotion === confirmation.member.roleAfterDemotion,
        ) && (
          <MemberConfirmation
            change={confirmation}
            self={confirmation.member.clerkUserId === userId}
            busy={busy}
            organization={organization}
            roles={roles}
            close={() => setConfirmation(undefined)}
            save={change.mutate}
          />
        )}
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
              enabled={enabled}
              roles={roles}
              inviteAdmin={(emailAddress) =>
                change.mutate({
                  run: () =>
                    organization.inviteMember({
                      emailAddress,
                      role: 'org:admin',
                    }),
                })
              }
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
              restoredFor={members.filter(
                (m) => panel.id && m.roleAfterDemotion === panel.id,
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

function hasOtherAdmin(members: Member[], userId: string) {
  return members.some(
    (member) =>
      member.role === 'org:admin' &&
      !!member.clerkUserId &&
      member.clerkUserId !== userId,
  );
}

const MembersTable = memo(function MembersTable({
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
  const canStepDown = hasOtherAdmin(members, userId);
  const search = filter.trim().toLowerCase();
  const visibleMembers = members.filter((m) =>
    m.email.toLowerCase().includes(search),
  );
  return (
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
          '[&_th:last-child]:w-12 sm:[&_th:last-child]:w-16 [&_th:nth-child(2)]:w-[44%] sm:[&_th:nth-child(2)]:w-56 [&_th:nth-child(2)]:pl-7 max-sm:[&_th:nth-child(2)]:pl-5',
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
                  {row.original.clerkUserId === userId && (
                    <Pill appearance="outlined">You</Pill>
                  )}
                </div>
              ),
            },
            {
              id: 'role',
              header: 'Role',
              cell: ({ row: { original: member } }) =>
                (!member.clerkUserId && member.role === 'org:admin') ||
                member.role === 'unknown' ||
                (member.clerkUserId === userId &&
                  (!canStepDown || member.role !== 'org:admin')) ? (
                  <span className="text-subtle flex h-8 items-center gap-2 px-3">
                    {roles.find((r) => r.id === member.role)?.name ??
                      'Unknown role'}
                    {member.clerkUserId === userId &&
                    member.role === 'org:admin' ? (
                      <Tooltip>
                        <TooltipTrigger aria-label="Why is my role locked?">
                          <RiLockLine
                            className="text-muted h-3.5 w-3.5"
                            aria-hidden="true"
                          />
                        </TooltipTrigger>
                        <TooltipContent>
                          Make another member an admin before giving up admin
                          access.
                        </TooltipContent>
                      </Tooltip>
                    ) : (
                      <RiLockLine
                        className="text-muted h-3.5 w-3.5 shrink-0"
                        aria-hidden="true"
                      />
                    )}
                  </span>
                ) : (
                  <RoleSelect
                    roles={
                      member.clerkUserId
                        ? roles
                        : roles.filter((r) => r.id !== 'org:admin')
                    }
                    label={'Role for ' + member.email}
                    placeholder="Needs assignment"
                    value={member.role}
                    disabled={busy}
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
                ),
            },
            {
              id: 'actions',
              header: () => <span className="sr-only">Actions</span>,
              cell: ({ row: { original: member } }) =>
                member.clerkUserId &&
                (member.clerkUserId !== userId ||
                  (canStepDown && member.role === 'org:admin')) &&
                member.role !== 'unknown' ? (
                  <MemberActions
                    self={member.clerkUserId === userId}
                    member={member}
                    busy={busy}
                    select={setConfirmation}
                  />
                ) : null,
            },
          ]}
        />
      </div>
    </section>
  );
});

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
  roles: Pick<Role, 'id' | 'name'>[];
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
  enabled,
  inviteAdmin,
  roles,
  busy,
  close,
  save,
}: {
  roles: Role[];
  busy: boolean;
  close: () => void;
  save: (change: Change) => void;
  enabled: boolean;
  inviteAdmin: (email: string) => void;
}) {
  const [email, setEmail] = useState('');
  const [role, setRole] = useState('');
  const ready = !busy && !!email.trim() && roles.some((r) => r.id === role);

  return (
    <form
      className="flex flex-col gap-6"
      onSubmit={(e) => {
        e.preventDefault();
        if (!ready) return;
        if (role === 'org:admin') return inviteAdmin(email.trim());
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
          {role === 'org:admin'
            ? 'Admins have full access to all environments and can manage members and roles.'
            : 'This role applies to all environments, including production.'}
          {!enabled &&
            role &&
            !isBuiltIn(role) &&
            ' Preparing this invitation turns on custom roles, even if delivery fails. New members will need a role. Current members keep their access.'}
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
