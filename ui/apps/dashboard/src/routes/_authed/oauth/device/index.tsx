import { useEffect, useMemo, useRef, useState } from 'react';
import { Alert } from '@inngest/components/Alert';
import { Button } from '@inngest/components/Button';
import { Input } from '@inngest/components/Forms/Input';
import type { Option } from '@inngest/components/Select/Select';
import {
  AccessDetails,
  COMPUTE_CARD_GRANTS,
  ComputeAccessCard,
  computeCardLevels,
} from '@/components/OAuth/ComputeConsent';
import { ComputeConsentPreview } from '@/components/OAuth/ComputeConsentPreview';
import { CredentialForm } from '@/components/OAuth/CredentialForm';
import { useAuth, useOrganizationList } from '@clerk/tanstack-react-start';
import {
  createFileRoute,
  Link,
  useLocation,
  useNavigate,
} from '@tanstack/react-router';

import {
  PermissionPicker,
  type PermissionGroup,
  type PermissionLevel,
} from '@/components/OAuth/PermissionPicker';
import { SandboxUpgradeNotice } from '@/components/Sandboxes/SandboxUpgradeNotice';
import { useEnvironments } from '@/queries/environments';
import { credentialEnvironmentOptions } from '@/components/OAuth/credentialEnvironments';
import {
  requestedPermissionLevels,
  selectedPermissionGrants,
} from '@/components/OAuth/permissionSelection';

type Search = {
  preview?: 'compute';
  // set by `inngest deploy`.  it only picks what the page shows first.
  intent?: 'compute';
  request?: string;
  user_code?: string;
};

type AuthorizationDetails = {
  client_id: string;
  client_name: string;
  user_code?: string;
  flow: 'device' | 'authorization_code';
  redirect_host?: string;
  default_session_name: string;
  account_id: string;
  account_name: string;
  requested_scopes: string[];
  permission_groups: PermissionGroup[];
};

type LoadedAuthorizationDetails = AuthorizationDetails & {
  request: string;
};

type Boundary = 'single_env' | 'all_envs';

// the Inngest Compute card always grants this duration
const DEFAULT_DURATION_DAYS = 30;

export const Route = createFileRoute('/_authed/oauth/device/')({
  component: DeviceAuthorizationRoute,
  validateSearch: (search: Record<string, unknown>): Search => ({
    preview:
      (import.meta.env.DEV || import.meta.env.VITE_VERCEL_ENV === 'preview') &&
      search.preview === 'compute' &&
      search.request == null &&
      search.user_code == null
        ? 'compute'
        : undefined,
    intent: search.intent === 'compute' ? 'compute' : undefined,
    request: typeof search.request === 'string' ? search.request : undefined,
    user_code:
      typeof search.user_code === 'string' ? search.user_code : undefined,
  }),
});

function DeviceAuthorizationRoute() {
  const search = Route.useSearch();
  const navigate = useNavigate();

  if (search.preview === 'compute')
    return (
      <Page>
        <ComputeConsentPreview />
      </Page>
    );

  return (
    <OAuthAuthorizationPage
      initialRequest={search.request}
      initialUserCode={search.user_code}
      intent={search.intent}
      allowCodeEntry
      onResolve={(request, userCode) =>
        navigate({
          to: '/oauth/device',
          search: { intent: search.intent, request, user_code: userCode },
        })
      }
    />
  );
}

type OAuthAuthorizationProps = {
  initialRequest?: string;
  initialUserCode?: string;
  intent?: 'compute';
  allowCodeEntry?: boolean;
  onResolve?: (request: string, userCode: string) => Promise<unknown>;
};

export function OAuthAuthorizationPage(props: OAuthAuthorizationProps) {
  const { userId, orgId } = useAuth();
  // reset consent when the user, account, or request changes
  return (
    <OAuthAuthorizationForm
      key={JSON.stringify([
        userId,
        orgId,
        props.initialRequest,
        props.initialUserCode,
      ])}
      {...props}
    />
  );
}

function OAuthAuthorizationForm({
  initialRequest,
  initialUserCode,
  intent,
  allowCodeEntry = false,
  onResolve,
}: OAuthAuthorizationProps) {
  const { getToken } = useAuth();
  const [
    {
      data: environments,
      fetching: environmentsLoading,
      error: environmentsError,
    },
  ] = useEnvironments();
  const activeSubmission = useRef<AbortController | null>(null);
  useEffect(() => () => activeSubmission.current?.abort(), []);
  const request = initialRequest ?? '';
  const [userCode, setUserCode] = useState('');
  const [details, setDetails] = useState<LoadedAuthorizationDetails | null>(
    null,
  );
  const [permissionLevels, setPermissionLevels] = useState<
    Record<string, PermissionLevel>
  >({});
  const [boundary, setBoundary] = useState<Boundary>('single_env');
  const [workspace, setWorkspace] = useState<Option | null>(null);
  const [durationDays, setDurationDays] = useState(DEFAULT_DURATION_DAYS);
  const [sessionName, setSessionName] = useState('Inngest');
  const [loading, setLoading] = useState(
    Boolean(initialRequest && (!allowCodeEntry || initialUserCode)),
  );
  const [submitting, setSubmitting] = useState(false);
  const [done, setDone] = useState<'approved' | 'denied' | null>(null);
  const [canDeploy, setCanDeploy] = useState(false);
  const [customized, setCustomized] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const environmentGroups = useMemo(
    () => credentialEnvironmentOptions(environments ?? []),
    [environments],
  );
  const environmentOptions = environmentGroups.flatMap((group) => group.opts);
  const production = environmentGroups.find(
    (group) => group.label === 'Production',
  )?.opts[0];

  // the Inngest Compute card replaces the form for `inngest deploy`, unless
  // this user cannot grant a deploy or there is no Production to deploy to
  const computeLevels =
    intent === 'compute' && details?.flow === 'device'
      ? computeCardLevels(details.permission_groups, details.requested_scopes)
      : null;
  const showComputeCard =
    computeLevels !== null &&
    !customized &&
    !environmentsError &&
    (environmentsLoading || production !== undefined);

  const selectedPermissions = useMemo(() => {
    return selectedPermissionGrants(
      details?.permission_groups ?? [],
      permissionLevels,
    );
  }, [details?.permission_groups, permissionLevels]);

  useEffect(() => {
    const requestID = initialRequest;
    const submittedUserCode = initialUserCode;
    if (!requestID || (allowCodeEntry && !submittedUserCode)) {
      setDetails(null);
      setLoading(false);
      return;
    }

    const controller = new AbortController();
    setLoading(true);
    setError(null);
    setDetails(null);
    setPermissionLevels({});
    setBoundary('single_env');
    setWorkspace(null);
    setDone(null);
    const loadAuthorization = async () => {
      try {
        const response = await apiRequest<AuthorizationDetails>(
          getToken,
          `/oauth/authorization?request=${encodeURIComponent(requestID)}${
            submittedUserCode
              ? `&user_code=${encodeURIComponent(submittedUserCode)}`
              : ''
          }`,
          undefined,
          controller.signal,
        );
        if (controller.signal.aborted) return;
        setDetails({ ...response, request: requestID });
        setSessionName(response.default_session_name);
        // start with the client's requested access selected
        setPermissionLevels(
          requestedPermissionLevels({
            groups: response.permission_groups,
            scopes: response.requested_scopes,
          }),
        );
      } catch (err) {
        if (!controller.signal.aborted) {
          setError(errorMessage(err));
        }
      } finally {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      }
    };

    void loadAuthorization();

    return () => controller.abort();
  }, [allowCodeEntry, getToken, initialRequest, initialUserCode]);

  async function resolveCode() {
    const controller = new AbortController();
    activeSubmission.current = controller;
    setSubmitting(true);
    setError(null);
    try {
      const response = await apiRequest<{
        request: string;
        user_code: string;
      }>(
        getToken,
        '/oauth/device/authorization/resolve',
        {
          user_code: userCode,
        },
        controller.signal,
      );
      if (controller.signal.aborted) return;
      await onResolve?.(response.request, response.user_code);
    } catch (err) {
      if (!controller.signal.aborted) setError(errorMessage(err));
    } finally {
      if (!controller.signal.aborted) setSubmitting(false);
    }
  }

  async function approve() {
    if (!details) return;
    if (
      boundary === 'single_env' &&
      (environmentsLoading || environmentsError)
    ) {
      setError('Wait for environments to load successfully.');
      return;
    }
    if (
      boundary === 'single_env' &&
      !environmentOptions.some((option) => option.id === workspace?.id)
    ) {
      setError('Select an environment.');
      return;
    }
    if (sessionName.trim().length > 128) {
      setError('Session name must be at most 128 characters.');
      return;
    }
    if (selectedPermissions.length === 0) {
      setError('Select at least one permission.');
      return;
    }
    setCanDeploy(
      intent === 'compute' &&
        boundary === 'single_env' &&
        selectedPermissions.some((grant) => grant.startsWith('images:write:')),
    );
    await submitAuthorization('approved', {
      request: details.request,
      permission_grants: selectedPermissions,
      resource_boundary_mode: boundary,
      workspace_id: boundary === 'single_env' ? workspace?.id : null,
      session_name: sessionName,
      session_duration_days: durationDays,
    });
  }

  async function approveCompute() {
    if (!details || !computeLevels || !production) return;
    setCanDeploy(true);
    await submitAuthorization('approved', {
      request: details.request,
      permission_grants: selectedPermissionGrants(
        details.permission_groups,
        computeLevels,
      ),
      resource_boundary_mode: 'single_env',
      workspace_id: production.id,
      session_name: sessionName,
      session_duration_days: durationDays,
    });
  }

  // the full form starts from the card's choices
  function customize() {
    if (!computeLevels) return;
    setPermissionLevels(computeLevels);
    setBoundary('single_env');
    setWorkspace(production ?? null);
    setCustomized(true);
  }

  async function deny() {
    if (!details) return;
    await submitAuthorization('denied', { request: details.request });
  }

  async function submitAuthorization(
    decision: 'approved' | 'denied',
    body: unknown,
  ) {
    setSubmitting(true);
    setError(null);
    const controller = new AbortController();
    activeSubmission.current = controller;
    try {
      const response = await apiRequest<{ redirect_uri?: string }>(
        getToken,
        `/oauth/authorization${decision === 'denied' ? '/deny' : ''}`,
        body,
        controller.signal,
      );
      if (controller.signal.aborted) return;
      if (response.redirect_uri) {
        // keep the one-time callback out of browser history
        window.location.replace(response.redirect_uri);
        return;
      }
      setDone(decision);
    } catch (err) {
      if (!controller.signal.aborted) setError(errorMessage(err));
    } finally {
      if (!controller.signal.aborted) setSubmitting(false);
    }
  }

  if (done) {
    const deployNext = done === 'approved' && canDeploy;
    return (
      <Page>
        <h1 className="text-basis text-2xl">
          {deployNext
            ? 'Inngest CLI connected'
            : done === 'approved'
            ? 'Access approved'
            : 'Access denied'}
        </h1>
        <p className="text-subtle">
          {deployNext
            ? 'Return to your terminal to deploy your app to Inngest Compute.'
            : 'You can close this page and return to the CLI.'}
        </p>
      </Page>
    );
  }

  if (!request && allowCodeEntry) {
    return (
      <Page>
        <h1 className="text-basis text-2xl">Connect the Inngest CLI</h1>
        <p className="text-subtle">Enter the code shown by the CLI.</p>
        <Input
          id="device-code"
          label="Code"
          placeholder="ABCD-EFGH"
          value={userCode}
          onChange={(event) => setUserCode(event.target.value.toUpperCase())}
          disabled={submitting}
        />
        {error && <Alert severity="error">{error}</Alert>}
        <div className="flex justify-end">
          <Button
            kind="primary"
            label="Continue"
            onClick={resolveCode}
            loading={submitting}
            disabled={submitting || userCode.trim() === ''}
          />
        </div>
      </Page>
    );
  }

  if (!request) {
    return (
      <Page>
        <h1 className="text-basis text-2xl">This request is not available</h1>
      </Page>
    );
  }

  if (loading) {
    return (
      <Page>
        <p className="text-subtle">Loading request...</p>
      </Page>
    );
  }

  if (!details) {
    return (
      <Page>
        <h1 className="text-basis text-2xl">This request is not available</h1>
        {error && <Alert severity="error">{error}</Alert>}
        {allowCodeEntry && initialUserCode && <SwitchOrganizationLink />}
      </Page>
    );
  }

  if (details.permission_groups.length === 0) {
    return (
      <Page>
        <h1 className="text-basis text-2xl">Connect {details.client_name}</h1>
        <p className="text-subtle">
          Your role in {details.account_name.trim() || 'this organization'}{' '}
          doesn’t include any of the permissions this app requested.
        </p>
        {allowCodeEntry && initialUserCode && (
          <SwitchOrganizationLink disabled={submitting} />
        )}
        {error && <Alert severity="error">{error}</Alert>}
        <Button
          kind="secondary"
          label="Cancel"
          onClick={deny}
          disabled={submitting}
        />
      </Page>
    );
  }

  if (showComputeCard) {
    return (
      <Page>
        <div className="flex flex-col gap-1.5">
          <h1 className="text-basis text-2xl">Connect Inngest CLI</h1>
          <p className="text-subtle text-sm">
            Allow the CLI to deploy apps to Inngest Compute for{' '}
            <strong className="text-basis font-medium">
              {details.account_name.trim() || 'your Inngest account'}
            </strong>
            .
          </p>
          <SwitchOrganizationLink disabled={submitting} />
        </div>
        <div className="border-subtle bg-canvasSubtle flex flex-col gap-2 rounded-md border p-4">
          <p className="text-subtle text-sm">
            Check the code in your terminal. If it doesn’t match, cancel.
          </p>
          <code className="text-basis text-2xl tracking-widest">
            {details.user_code}
          </code>
        </div>
        <div className="flex flex-col gap-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h2 className="text-basis text-base">Requested access</h2>
            <Button
              kind="primary"
              appearance="outlined"
              size="small"
              label="Customize permissions"
              onClick={customize}
              // customize starts the form on Production, which needs the environments
              disabled={submitting || environmentsLoading}
            />
          </div>
          <div className="bg-canvasSubtle rounded-lg p-0.5">
            <ComputeAccessCard
              includeRequestedPermissions={COMPUTE_CARD_GRANTS === 'requested'}
            />
            <AccessDetails
              account={details.account_name.trim() || 'Your Inngest account'}
              environment={production?.name ?? 'Production'}
              expires={expirationName(durationDays)}
            />
          </div>
        </div>
        {error && <Alert severity="error">{error}</Alert>}
        <div className="flex gap-2">
          <Button
            kind="primary"
            size="large"
            label="Approve access"
            onClick={approveCompute}
            loading={submitting}
            disabled={submitting || !production}
          />
          <Button
            kind="primary"
            size="large"
            appearance="outlined"
            label="Cancel"
            onClick={deny}
            disabled={submitting}
          />
        </div>
      </Page>
    );
  }

  return (
    <Page>
      <div className="flex flex-col gap-1">
        <h1 className="text-basis text-2xl">Connect {details.client_name}</h1>
        {details.flow === 'authorization_code' && details.client_id && (
          <p className="text-basis break-all text-sm">
            Client ID: {details.client_id}
          </p>
        )}
        <p className="text-subtle">
          Grant access to{' '}
          <strong className="text-basis font-medium">
            {details.account_name.trim() || 'your Inngest account'}
          </strong>
          .{' '}
          {details.flow === 'device' &&
            'Log out from the CLI to revoke this session.'}
        </p>
        {details.flow === 'device' && (
          <SwitchOrganizationLink disabled={submitting} />
        )}
        {details.redirect_host && (
          <p className="text-subtle">
            You will return to {details.redirect_host}.
          </p>
        )}
      </div>

      {details.flow === 'device' && (
        <div className="border-subtle bg-canvasSubtle flex flex-col gap-2 rounded border p-3">
          <p className="text-subtle text-sm">
            Check this matches the code in your terminal. Cancel if it does not.
          </p>
          <code className="text-basis whitespace-nowrap text-2xl tracking-widest">
            {details.user_code}
          </code>
        </div>
      )}

      {details.flow === 'device' && (
        <SandboxUpgradeNotice refSource="app-cli-login" />
      )}

      {computeLevels && customized && (
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p className="text-subtle text-sm">
            To deploy, choose one environment and give Images write access.
          </p>
          <Button
            kind="primary"
            appearance="outlined"
            size="small"
            label="Reset to Compute preset"
            onClick={() => {
              // the card hides the name, so don't submit one typed here
              setSessionName(details.default_session_name);
              setDurationDays(DEFAULT_DURATION_DAYS);
              setCustomized(false);
            }}
            disabled={submitting}
          />
        </div>
      )}

      <CredentialForm
        name={sessionName}
        nameLabel="Session name"
        onNameChange={setSessionName}
        expiration={{
          value: {
            id: String(durationDays),
            name: expirationName(durationDays),
          },
          options: [7, 30, 90, 365].map((days) => ({
            id: String(days),
            name: expirationName(days),
          })),
          onChange: (option) => setDurationDays(Number(option.id)),
        }}
        allEnvironments={boundary === 'all_envs'}
        onAllEnvironmentsChange={(all) =>
          setBoundary(all ? 'all_envs' : 'single_env')
        }
        environment={workspace}
        environmentGroups={environmentGroups}
        onEnvironmentChange={setWorkspace}
        permissions={
          <PermissionPicker
            groups={details.permission_groups}
            levels={permissionLevels}
            disabled={submitting}
            onChange={setPermissionLevels}
          />
        }
        selectedResourceCount={
          details.permission_groups.filter(
            (group) => (permissionLevels[group.resource] ?? 'none') !== 'none',
          ).length
        }
        disabled={submitting}
        error={
          <>
            {environmentsError && boundary === 'single_env' && (
              <Alert severity="error">
                Could not load environments. Reload the page to try again.
              </Alert>
            )}
            {error && <Alert severity="error">{error}</Alert>}
          </>
        }
        actions={
          <>
            <Button
              kind="primary"
              label="Approve"
              onClick={approve}
              loading={submitting}
              disabled={
                submitting ||
                selectedPermissions.length === 0 ||
                (boundary === 'single_env' &&
                  (!workspace ||
                    environmentsLoading ||
                    Boolean(environmentsError)))
              }
            />
            <Button
              appearance="outlined"
              kind="secondary"
              label="Cancel"
              onClick={deny}
              disabled={submitting}
            />
          </>
        }
      />
    </Page>
  );
}

function SwitchOrganizationLink({ disabled }: { disabled?: boolean }) {
  const { userMemberships } = useOrganizationList({
    userMemberships: { pageSize: 2 },
  });
  const returnUrl = useLocation({ select: (location) => location.href });

  if ((userMemberships.count ?? 0) < 2) return null;

  return (
    <Link
      to="/organization-list/$"
      params={{ _splat: '' }}
      search={{ redirect_url: returnUrl }}
      disabled={disabled}
      className="text-link w-fit text-sm underline"
    >
      Switch organization
    </Link>
  );
}

function Page({ children }: { children: React.ReactNode }) {
  return (
    <main className="mx-auto flex w-full max-w-xl flex-col gap-8 px-4 py-8 sm:px-0">
      {children}
    </main>
  );
}

async function apiRequest<T = unknown>(
  getToken: () => Promise<string | null>,
  path: string,
  body?: unknown,
  signal?: AbortSignal,
): Promise<T> {
  const token = await getToken();
  signal?.throwIfAborted();
  const response = await fetch(new URL(path, import.meta.env.VITE_API_URL), {
    method: body === undefined ? 'GET' : 'POST',
    credentials: 'include',
    headers: {
      Accept: 'application/json',
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(body === undefined ? {} : { 'Content-Type': 'application/json' }),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal,
  });
  const payload = (await response.json()) as T & {
    error?: string;
    error_description?: string;
  };
  if (!response.ok) {
    throw new Error(
      payload.error_description ?? payload.error ?? 'Request failed.',
    );
  }
  return payload;
}

function errorMessage(error: unknown) {
  if (error instanceof Error) return error.message;
  return 'Request failed.';
}

function expirationName(days: number) {
  if (days === 365) return '1 year';
  return `${days} days`;
}
