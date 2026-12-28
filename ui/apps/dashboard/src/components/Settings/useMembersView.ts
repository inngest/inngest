import { useLocation } from '@tanstack/react-router';

import { useBooleanFlag } from '@/components/FeatureFlags/hooks';

const membersPath = '/settings/organization/organization-members';

export function useMembersView() {
  const { pathname } = useLocation();
  const { value: enabled, isReady } = useBooleanFlag('dashboard-rbac');

  if (pathname !== membersPath && !pathname.startsWith(membersPath + '/'))
    return;
  if (!isReady) return 'loading';
  if (enabled) return 'roles';
}
