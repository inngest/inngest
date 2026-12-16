import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from 'react';
import { useQuery } from 'urql';

import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
import { PageLoading } from '@/components/Layout/PageLoading';
import { permissionDenied } from './permissionErrors';
import { graphql } from '@/gql';

const PERMISSIONS_TIMEOUT_MS = 10_000;

const query = graphql(`
  query DashboardPermissions {
    session {
      permissions
    }
  }
`);

const PermissionContext = createContext<{
  permissions: readonly string[];
  loading: boolean;
  failed: boolean;
} | null>(null);

export function PermissionProvider({ children }: { children: ReactNode }) {
  const { value, isReady } = useBooleanFlag('dashboard-rbac');
  const enabled = isReady && value;
  const lastDenial = useRef(0);
  const [timedOut, setTimedOut] = useState(false);
  const [lastReads, setLastReads] = useState<readonly string[]>();
  const pause = !enabled || timedOut;
  const [{ data, error, fetching }, refresh] = useQuery({
    query,
    pause,
    requestPolicy: 'network-only',
  });

  useEffect(() => {
    if (!enabled) {
      setTimedOut(false);
      return;
    }
    if (!fetching || timedOut) return;
    const timer = window.setTimeout(
      () => setTimedOut(true),
      PERMISSIONS_TIMEOUT_MS,
    );
    return () => window.clearTimeout(timer);
  }, [enabled, fetching, timedOut]);

  const retry = useCallback(() => {
    if (timedOut) setTimedOut(false);
    else if (!fetching) refresh({ requestPolicy: 'network-only' });
  }, [timedOut, fetching, refresh]);

  useEffect(() => {
    if (!enabled) return;
    const onFocus = retry;
    const onDenied = () => {
      const now = Date.now();
      if (fetching || now - lastDenial.current < PERMISSIONS_TIMEOUT_MS) return;
      lastDenial.current = now;
      onFocus();
    };
    window.addEventListener('focus', onFocus);
    window.addEventListener(permissionDenied, onDenied);
    return () => {
      window.removeEventListener('focus', onFocus);
      window.removeEventListener(permissionDenied, onDenied);
    };
  }, [enabled, fetching, retry]);

  const permissions = Array.isArray(data?.session?.permissions)
    ? data.session.permissions
    : undefined;
  const networkFailure =
    error?.networkError &&
    !error.graphQLErrors.length &&
    (!error.response ||
      error.response.status === 429 ||
      error.response.status >= 500);
  const transient = timedOut || Boolean(networkFailure);

  // The parent remounts on identity changes. Only keep reads during an outage.
  useEffect(() => {
    if (!enabled) {
      setLastReads(undefined);
    } else if (!transient && !fetching) {
      setLastReads(
        error ? undefined : permissions?.filter((id) => id.includes(':read:')),
      );
    }
  }, [enabled, transient, fetching, error, permissions]);

  if (!isReady) return <PageLoading />;

  const current = transient
    ? lastReads
    : error
    ? undefined
    : permissions ?? (fetching ? lastReads : undefined);
  const access = enabled
    ? {
        permissions: current ?? [],
        loading: !current && fetching && !timedOut,
        failed: !current && (timedOut || !fetching),
      }
    : null;
  return (
    <PermissionContext.Provider value={access}>
      {enabled && transient && lastReads && (
        <div
          role="status"
          className="bg-canvasSubtle text-muted px-4 py-2 text-sm"
        >
          Couldn’t refresh permissions. Changes are disabled.{' '}
          <button type="button" className="text-link underline" onClick={retry}>
            Retry
          </button>
        </div>
      )}
      {children}
    </PermissionContext.Provider>
  );
}

export function usePermissions() {
  const access = useContext(PermissionContext);
  return (permission: string, legacy = true) =>
    access === null ? legacy : access.permissions.includes(permission);
}

export function useCanQuery(...required: string[]) {
  const { isReady } = useBooleanFlag('dashboard-rbac');
  const can = usePermissions();
  return isReady && required.every((permission) => can(permission));
}

export function useCanSendEvent() {
  const can = usePermissions();
  return can('events:write:send');
}

export function usePageAccess(...required: string[]) {
  const access = useContext(PermissionContext);
  if (!required.length || !access) return 'allowed';
  if (access.failed) return 'error';
  if (access.loading) return 'loading';
  return required.every((id) => access.permissions.includes(id))
    ? 'allowed'
    : 'denied';
}
