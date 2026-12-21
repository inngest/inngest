import { useOrganization } from '@clerk/tanstack-react-start';
import { useComputeAccessState } from '@/components/Apps/useComputeAccess';
import { staticSlugs } from '@/utils/environments';

export function useComputeOverviewAccess(envSlug?: string) {
  const { organization, isLoaded } = useOrganization();
  const production = envSlug === staticSlugs.production;
  const { compute, isPending } = useComputeAccessState(
    production,
    organization?.publicMetadata.accountID,
  );
  return { compute, isPending: production && (!isLoaded || isPending) };
}
