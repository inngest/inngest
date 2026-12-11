import { createContext, useContext, type ReactNode } from 'react';
import { useQuery } from 'urql';

import { useBooleanFlag } from '@/components/FeatureFlags/hooks';
import { graphql } from '@/gql';

const query = graphql(`
  query DashboardPermissions {
    session {
      permissions
    }
  }
`);

const PermissionContext = createContext<readonly string[] | null>(null);

export function PermissionProvider({ children }: { children: ReactNode }) {
  const { value: enabled } = useBooleanFlag('dashboard-rbac-ui');
  const [{ data, error }] = useQuery({ query, pause: !enabled });
  const permissions = error ? [] : (data?.session?.permissions ?? []);
  return (
    <PermissionContext.Provider value={enabled ? permissions : null}>
      {children}
    </PermissionContext.Provider>
  );
}

export function usePermissions() {
  const permissions = useContext(PermissionContext);
  return (permission: string, legacy = true) =>
    permissions === null ? legacy : permissions.includes(permission);
}
