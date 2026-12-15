import { auth } from '@clerk/tanstack-react-start/server';
import { ClientError, request } from 'graphql-request';

import { getLaunchDarklyClient } from '@/components/FeatureFlags/ServerLaunchDarkly';

const enforceDashboardPermissions = async (accountID: string) => {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    const client = await Promise.race([
      getLaunchDarklyClient(),
      new Promise<null>((resolve) => {
        timer = setTimeout(() => resolve(null), 2000);
      }),
    ]);
    if (!client) return false;
    return await client.variation(
      'dashboard-rbac-enforcement',
      { kind: 'account', key: accountID },
      false,
    );
  } catch {
    return false;
  } finally {
    clearTimeout(timer);
  }
};

const forbidden = () => Response.json({ error: 'Forbidden' }, { status: 403 });

export const requireInsightsPrompt = async () => {
  const { userId, orgId, sessionClaims, getToken } = await auth();
  if (!userId)
    return Response.json({ error: 'Please sign in' }, { status: 401 });
  const accountID = sessionClaims?.accountID;
  if (!orgId || typeof accountID !== 'string' || !accountID) return forbidden();
  if (!(await enforceDashboardPermissions(accountID))) return { userId };

  try {
    // Only use the Clerk identity that owns the chat channel. The shared client can fall back to a JWT cookie.
    const token = await getToken();
    if (!token) return forbidden();
    const { session } = await request<{
      session: { permissions: string[] } | null;
    }>(
      `${import.meta.env.VITE_API_URL}/gql`,
      'query InsightsAccess { session { permissions } }',
      {},
      { Authorization: `Bearer ${token}` },
    );
    return session?.permissions.includes('insights:read:prompt')
      ? { userId }
      : forbidden();
  } catch (error) {
    if (
      error instanceof ClientError &&
      (error.response.status === 403 ||
        error.response.errors?.some(
          (e) =>
            e.extensions?.code === 'FORBIDDEN' || e.message === 'forbidden',
        ))
    )
      return forbidden();
    return Response.json(
      { error: 'Unable to check permissions' },
      { status: 503 },
    );
  }
};
