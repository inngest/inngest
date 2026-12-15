import {
  createContext,
  useContext,
  useEffect,
  useState,
  type ReactNode,
} from 'react';
import { useQuery } from 'urql';

import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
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
  const { value: enabled } = useBooleanFlag('dashboard-rbac');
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

  useEffect(() => {
    if (!enabled) return;
    const onFocus = () => {
      if (timedOut) {
        setTimedOut(false);
      } else if (!fetching) {
        refresh({ requestPolicy: 'network-only' });
      }
    };
    window.addEventListener('focus', onFocus);
    return () => window.removeEventListener('focus', onFocus);
  }, [enabled, fetching, refresh, timedOut]);

  const permissions = Array.isArray(data?.session?.permissions)
    ? data.session.permissions
    : undefined;
  const networkFailure =
    error?.networkError &&
    !error.graphQLErrors.length &&
    (!error.response || error.response.status >= 500);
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
  // The dashboard sends events with the environment's event key.
  return can('events:write:send') && can('event_keys:read:list');
}

export function usePageAccess(required?: string) {
  const access = useContext(PermissionContext);
  if (!required || !access) return 'allowed';
  if (access.failed) return 'error';
  if (access.loading) return 'loading';
  return access.permissions.includes(required) ? 'allowed' : 'denied';
}
