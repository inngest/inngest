import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
import { toast } from 'sonner';
import { useMemo } from 'react';
import { useAuth } from '@clerk/tanstack-react-start';

type GetSessionToken = (options?: {
  skipCache?: boolean;
}) => Promise<string | null>;

export type InngestAPIFetch = (
  pathname: string,
  init?: RequestInit,
) => Promise<Response>;

export function createInngestAPIFetch(
  getToken: GetSessionToken,
  environmentSlug?: string,
  showPermissionErrors = false,
): InngestAPIFetch {
  return async (pathname, init = {}) => {
    const request = async (skipTokenCache = false) => {
      const headers = new Headers(init.headers);
      const sessionToken = skipTokenCache
        ? await getToken({ skipCache: true })
        : await getToken();
      if (sessionToken) {
        headers.set('Authorization', `Bearer ${sessionToken}`);
      }
      if (environmentSlug) {
        headers.set('X-Inngest-Env', environmentSlug);
      }

      return fetch(new URL(pathname, import.meta.env.VITE_API_URL), {
        ...init,
        // Non-Clerk sessions (e.g. marketplace) authenticate with a non-Clerk
        // JWT cookie. Clerk sessions use the bearer token above.
        credentials: 'include',
        headers,
      });
    };

    const first = await request();
    const response = first.status === 401 ? await request(true) : first;
    if (showPermissionErrors && response.status === 403) {
      toast.error("Your role doesn't allow this action.", {
        id: 'permission-denied',
      });
    }
    return response;
  };
}

export function useInngestAPIFetch(environmentSlug?: string): InngestAPIFetch {
  const { getToken } = useAuth();
  const { value: showPermissionErrors } = useBooleanFlag('dashboard-rbac-ui');

  return useMemo(
    () =>
      createInngestAPIFetch(getToken, environmentSlug, showPermissionErrors),
    [environmentSlug, getToken, showPermissionErrors],
  );
}
