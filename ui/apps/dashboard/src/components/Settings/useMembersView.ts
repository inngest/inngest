import { useAuth } from '@clerk/tanstack-react-start';
import { useLocation } from '@tanstack/react-router';

import { useBooleanFlag } from '@/components/FeatureFlags/hooks';

export const membersPath = '/settings/organization/organization-members';

export function useMembersView() {
  const { pathname, search } = useLocation();
  const { value: enabled } = useBooleanFlag('dashboard-rbac');
  const { orgRole } = useAuth();

  if (!enabled || pathname.replace(/\/$/, '') !== membersPath) return;
  return orgRole === 'org:admin' && search.manageMembers === true
    ? 'manage'
    : 'roles';
}
