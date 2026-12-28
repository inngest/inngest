import { useOrganization } from '@clerk/tanstack-react-start';

import { usePermissions } from '@/queries/usePermissions';

export function useSecretPermissions() {
  const { membership, isLoaded } = useOrganization();
  const can = usePermissions();
  const isAdmin = membership?.role === 'org:admin';

  return {
    isLoaded,
    canList: can('env_secrets:read:list', isAdmin),
    canManage: can('env_secrets:write:manage', isAdmin),
  };
}
