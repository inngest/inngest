import { useState } from 'react';
import { useAuth, useOrganization } from '@clerk/tanstack-react-start';
import { Alert } from '@inngest/components/Alert';
import { Button } from '@inngest/components/Button';
import { Input } from '@inngest/components/Forms/Input';
import { Pill } from '@inngest/components/Pill';
import { Skeleton } from '@inngest/components/Skeleton';
import Tabs from '@inngest/components/Tabs/Tabs';
import { Table } from '@inngest/components/Table';
import { cn } from '@inngest/components/utils/classNames';
import { RiAddLine } from '@remixicon/react';
import { useMutation, useQuery } from '@tanstack/react-query';

import { PageLoading } from '@/components/Layout/PageLoading';
import type { PermissionGroup } from '@/components/OAuth/PermissionPicker';
import { SettingsPanel } from '@/components/Settings/SettingsPanel';
import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';

import { isBuiltIn, RoleEditor, type Role, type Change } from './RoleEditor';
import { MemberConfirmation } from './MemberActions';
import { hasOtherAdmin, MembersTable } from './MembersTable';
import { RoleList } from './RoleList';
import { RoleSelect } from './RoleSelect';
import {
  loadMemberships,
  memberRoster,
  MembershipSyncError,
  useOrganizationActions,
  pendingInvitations,
  type Invitation,
  type LocalMember,
  type Member,
  type MemberChange,
  type Organization,
  type OrganizationAction,
} from './useOrganizationActions';

type Directory = {
  invitations: Invitation[];
  roles: Role[];
  members: LocalMember[];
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
  if (!isLoaded || !orgLoaded) return <PageLoading />;
  if (
    pending &&
    pending.userId === userId &&
    (pending.leaving || pending.orgId === orgId)
  ) {
    if (retry.error && !(retry.error instanceof MembershipSyncError)) {
      return (
        <Alert severity="error">
          {retry.error.message}{' '}
          <button
            className="underline"
            onClick={() => {
              retry.reset();
              setPending(undefined);
            }}
          >
            Back to members
          </button>
        </Alert>
      );
    }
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
  const [tab, setTab] = useState('members');
  const [panel, setPanel] = useState<Role | 'invite'>();
  const [confirmation, setConfirmation] = useState<MemberChange>();
  const directory = useQuery({
    queryKey: ['dashboardRoles', orgId, userId, 'roster'],
    queryFn: async ({ signal }) => {
      const deadline = AbortSignal.any([signal, AbortSignal.timeout(10000)]);
      const [response, memberships] = await Promise.all([
        request(endpoint, { signal: deadline }),
        loadMemberships(organization, deadline),
      ]);
      if (!response.ok)
        throw new Error(
          response.status === 404
            ? 'Role management is unavailable for this organization. Refresh the page or try again later.'
            : 'Could not load roles. Check your admin access and try again.',
        );
      const data: Directory = await response.json();
      return {
        ...data,
        ...memberRoster(memberships, data.members, data.invitations),
      };
    },
    retry: false,
    gcTime: 0,
  });
  const actions = useOrganizationActions(
    organization,
    userId,
    directory.data?.members,
    directory.refetch,
  );
  const assignment = async (member: Member, role: string): Promise<Change> => {
    const local = await actions.ensureLocal(member);
    return {
      method: 'PUT',
      path: 'members/' + local.id,
      body: { role, clerkMembershipId: member.clerkMembershipId },
    };
  };
  const change = useMutation({
    mutationFn: async (
      input: Change | OrganizationAction | { member: Member; role: string },
    ) => {
      if ('run' in input || 'sync' in input) return actions.apply(input);
      const { method, path, body } =
        'member' in input ? await assignment(input.member, input.role) : input;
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
        retry: () => actions.apply({ sync, retry: true }),
      });
    },
    onSuccess: () => setPanel(undefined),
    onSettled: async (_, __, input) => {
      const refreshes: Promise<unknown>[] = [];
      if ('run' in input || 'sync' in input) {
        if (!input.sync)
          refreshes.push(directory.refetch(), actions.invitations.refetch());
        if (!input.sync || input.sync.action === 'accept')
          refreshes.push(actions.requests.refetch());
      } else {
        refreshes.push(directory.refetch());
        if ('path' in input && input.path.startsWith('invitations'))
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

  const loading = directory.isPending;
  const {
    roles = [],
    groups = [],
    roster: members = [],
  } = directory.data ?? {};
  const loadingInvitations =
    actions.invitations.isPending || actions.requests.isPending;
  const invitations = pendingInvitations(
    directory.data?.invitations ?? [],
    actions.invitations.data ?? [],
  );
  const requests = actions.requests.data ?? [];
  const busy = loading || change.isPending;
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
          onClick={() => change.mutate({ sync: retry, retry: true })}
        >
          Retry sync
        </button>
      )}
    </Alert>
  );

  return (
    <div className="mx-auto w-full max-w-[1040px] py-8 sm:py-[68px]">
      <header className="mb-5 flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-basis text-[28px] font-medium leading-9">
            Members &amp; roles
          </h1>
          <p className="text-muted mt-1 text-sm">
            Each member has one organization-wide role. Existing assignments
            stay the same.
          </p>
        </div>
        {tab === 'roles' ? (
          <Button
            className="text-sm"
            label="Create new role"
            icon={<RiAddLine />}
            iconSide="left"
            disabled={busy}
            onClick={() => edit({ id: '', name: '', grants: [] })}
          />
        ) : (
          <Button
            className="text-sm"
            label="Invite member"
            disabled={busy}
            onClick={() => edit('invite')}
          />
        )}
      </header>
      <div className="mb-4 flex flex-col gap-3 empty:hidden">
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
      </div>
      <Tabs value={tab} onValueChange={setTab}>
        <Tabs.List
          aria-label="Members and roles"
          className="mb-6 gap-2 min-[400px]:gap-6"
        >
          {[
            {
              value: 'members',
              title: 'Members',
              count: directory.data?.roster.length,
            },
            {
              value: 'invitations',
              title: 'Invitations & requests',
              count: loadingInvitations
                ? undefined
                : invitations.length + requests.length,
            },
            {
              value: 'roles',
              title: 'Roles',
              count: directory.data?.roles.length,
            },
          ].map(({ value, title, count }) => (
            <Tabs.Tab
              key={value}
              value={value}
              disabled={loading}
              title={`${title}\u00a0\u00a0${count ?? '\u2007'}`}
              className="h-9 min-w-fit max-w-none flex-none border-r-0 px-0.5 tabular-nums max-[380px]:text-xs data-[state=active]:after:bg-current data-[state=active]:after:text-muted"
            />
          ))}
        </Tabs.List>
        <Tabs.Content value="members">
          <MembersTable
            loading={loading}
            members={members}
            roles={roles}
            busy={busy}
            userId={userId}
            assign={(member, role) => change.mutate({ member, role })}
            setConfirmation={setConfirmation}
          />
        </Tabs.Content>
        <Tabs.Content value="invitations">
          <div className="flex flex-col gap-9">
            {!invitations.length &&
              !requests.length &&
              !actions.invitations.error &&
              !actions.requests.error &&
              (loadingInvitations ? (
                <div
                  role="status"
                  aria-label="Loading invitations and requests"
                >
                  <Skeleton className="h-5 w-44" />
                  <Skeleton className="mt-4 h-12 w-full" />
                </div>
              ) : (
                <p className="text-muted text-sm">
                  No pending invitations or join requests.
                </p>
              ))}
            {requests.length > 0 && (
              <section className="flex flex-col gap-4">
                <SectionTitle title="Join requests" count={requests.length} />
                <p className="text-subtle text-sm">
                  Anyone you accept joins as a Member.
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
                            'Decline request from ' +
                            r.publicUserData.identifier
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
                                ? {
                                    userId,
                                    email: identifier,
                                    action: 'accept',
                                  }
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
                                Delivery unconfirmed. Revoke before inviting
                                again.
                              </p>
                            )}
                          </>
                        ),
                      },
                      {
                        id: 'role',
                        header: 'Role',
                        cell: ({ row }) =>
                          roles.find((role) => role.id === row.original.role)
                            ?.name ?? 'Unknown role',
                      },
                      {
                        id: 'action',
                        header: () => <span className="sr-only">Actions</span>,
                        cell: ({ row: { original: invite } }) => (
                          <div className="flex justify-end">
                            <Button
                              label="Revoke"
                              aria-label={
                                'Revoke invitation for ' + invite.email
                              }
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
          </div>
        </Tabs.Content>
        <Tabs.Content value="roles">
          <RoleList
            roles={roles}
            members={members}
            groups={groups}
            busy={busy}
            edit={edit}
          />
        </Tabs.Content>
      </Tabs>
      {confirmation &&
        (confirmation.member.clerkUserId !== userId ||
          hasOtherAdmin(members, userId)) &&
        members.some(
          (m) =>
            m.clerkMembershipId === confirmation.member.clerkMembershipId &&
            m.role === confirmation.member.role &&
            m.clerkUserId === confirmation.member.clerkUserId,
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

function InviteMember({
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
