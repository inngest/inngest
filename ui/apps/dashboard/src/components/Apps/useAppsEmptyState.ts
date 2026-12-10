import { useEffect } from 'react';
import { useOrganization } from '@clerk/tanstack-react-start';
import { useQuery } from '@tanstack/react-query';
import { useClient, useQuery as useGraphQLQuery } from 'urql';
import { ComputeVerificationDocument } from '@/components/ComputeVerification/operations';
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
  });
  const displayOnboarding =
    isProduction && inventory.isSuccess && inventory.data;
  const checkAccess =
    displayOnboarding && !isArchived && typeof accountID === 'string';
  const [access] = useGraphQLQuery({
    query: ComputeVerificationDocument,
    pause: !checkAccess,
    requestPolicy: 'network-only',
  });
  const account = access.data?.account;
  const status = account?.computeVerification?.status;
  const compute =
    checkAccess &&
    !access.fetching &&
    !access.error &&
    account?.id === accountID &&
    (status === 'REQUIRED' || status === 'VERIFIED')
      ? { accountID: account.id, status }
      : null;
  const isLoading =
    (isProduction && inventory.isPending) || (checkAccess && !!access.fetching);

  const { refetch } = inventory;
  const shouldPoll = Boolean(compute);
  useEffect(() => {
    if (!shouldPoll) return;
    const timer = window.setInterval(() => {
      if (document.visibilityState === 'visible')
        void refetch({ cancelRefetch: false });
    }, 5000);
    return () => window.clearInterval(timer);
  }, [shouldPoll, refetch]);

  return { isLoading, displayOnboarding, compute };
}
