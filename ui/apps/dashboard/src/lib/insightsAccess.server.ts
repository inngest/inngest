import { auth } from '@clerk/tanstack-react-start/server';
import { request } from 'graphql-request';

const forbidden = () => Response.json({ error: 'Forbidden' }, { status: 403 });

export const requireInsightsPrompt = async () => {
  const { userId, orgId, getToken } = await auth();
  if (!userId)
    return Response.json({ error: 'Please sign in' }, { status: 401 });
  if (!orgId) return forbidden();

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
  } catch {
    return Response.json(
      { error: 'Unable to check permissions' },
      { status: 503 },
    );
  }
};
