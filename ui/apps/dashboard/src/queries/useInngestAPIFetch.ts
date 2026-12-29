import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
import { notifyForbidden, showForbiddenAction } from './permissionErrors';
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
    const url = new URL(pathname, import.meta.env.VITE_API_URL);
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

      return fetch(url, {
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
      const method = init.method?.toUpperCase() ?? 'GET';
      if (method === 'GET' || method === 'HEAD') {
        notifyForbidden();
        console.warn('Dashboard read forbidden', {
          method,
          path: url.pathname,
        });
      } else {
        showForbiddenAction();
      }
    }
    return response;
  };
}

export function useInngestAPIFetch(environmentSlug?: string): InngestAPIFetch {
  const { getToken } = useAuth();
  const { value: showPermissionErrors } = useBooleanFlag('dashboard-rbac');

  return useMemo(
    () =>
      createInngestAPIFetch(getToken, environmentSlug, showPermissionErrors),
    [environmentSlug, getToken, showPermissionErrors],
  );
}
