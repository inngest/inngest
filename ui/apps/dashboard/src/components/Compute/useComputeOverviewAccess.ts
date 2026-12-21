import { useOrganization } from '@clerk/tanstack-react-start';
import { useComputeAccessState } from '@/components/Apps/useComputeAccess';
import { EnvironmentType, type Environment } from '@/utils/environments';

// Compute shows in every environment but branches: an app deployed to a
// branch environment cannot use secrets, because branches do not get their
// parent environment's secrets.
export function useComputeOverviewAccess(
  env?: Pick<Environment, 'type' | 'hasParent'>,
) {
  const { organization, isLoaded } = useOrganization();
  const enabled =
    !!env && !env.hasParent && env.type !== EnvironmentType.BranchParent;
  const { compute, isPending } = useComputeAccessState(
    enabled,
    organization?.publicMetadata.accountID,
  );
  return { compute, isPending: enabled && (!isLoaded || isPending) };
}
