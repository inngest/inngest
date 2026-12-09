import { useOrganization } from '@clerk/tanstack-react-start';
import { useQuery } from '@tanstack/react-query';
import { useClient } from 'urql';
import { useComputeAccess } from './useComputeAccess';
import { useEnvironment } from '@/components/Environments/environment-context';
import { GetProductionAppsDocument } from '@/components/Onboarding/data';
import { staticSlugs } from '@/utils/environments';

export function useAppsEmptyState(envSlug: string, isArchived: boolean) {
  const env = useEnvironment();
  const { organization } = useOrganization();
  const accountID = organization?.publicMetadata.accountID;
  const isProduction = envSlug === staticSlugs.production;
  const client = useClient();
  const inventory = useQuery({
    queryKey: ['apps-page-empty', env.id, organization?.id],
    enabled: isProduction,
    queryFn: async () => {
      const result = await client
        .query(
          GetProductionAppsDocument,
          { envID: env.id },
          { requestPolicy: 'network-only' },
        )
        .toPromise();
      if (result.error || !result.data)
        throw result.error ?? new Error('Production apps unavailable');
      const { apps, unattachedSyncs } = result.data.environment;
      return apps.length === 0 && unattachedSyncs.length === 0;
    },
    refetchInterval: (query) => (query.state.data === true ? 5000 : false),
  });
  const displayOnboarding =
    isProduction && inventory.isSuccess && inventory.data;
  const compute = useComputeAccess(displayOnboarding && !isArchived, accountID);
  const isLoading = isProduction && inventory.isPending;

  return { isLoading, displayOnboarding, compute };
}
