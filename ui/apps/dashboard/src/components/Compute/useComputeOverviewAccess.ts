import { useOrganization } from '@clerk/tanstack-react-start';
import { useComputeAccessState } from '@/components/Apps/useComputeAccess';
import { supportsCompute, type Environment } from '@/utils/environments';

// Compute is for every environment but branches: an app deployed to a branch
// environment cannot use secrets, because branches do not get their parent
// environment's secrets. Access is still checked in a branch, so that a link
// to a branch's Compute page can say why it is not available.
export function useComputeOverviewAccess(
  env?: Pick<Environment, 'type' | 'hasParent'>,
) {
  const { organization, isLoaded } = useOrganization();
  const enabled = !!env;
  const branch = !!env && !supportsCompute(env);
  const { compute, isPending } = useComputeAccessState(
    enabled,
    organization?.publicMetadata.accountID,
  );
  return { compute, branch, isPending: enabled && (!isLoaded || isPending) };
}
