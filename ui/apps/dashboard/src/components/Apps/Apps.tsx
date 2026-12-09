import { SkeletonCard } from '@inngest/components/Apps/AppCard';

import { useComputeAccess } from './useComputeAccess';
import { ComputeHostingCard } from './ComputeHostingCard';
import AppCards from '@/components/Apps/AppCards';
import AppFAQ from '@/components/Apps/AppFAQ';
import {
  EmptyActiveCard,
  EmptyArchivedCard,
} from '@/components/Apps/EmptyAppsCard';
import { UnattachedSyncsCard } from '@/components/Apps/UnattachedSyncsCard';
import { useEnvironment } from '@/components/Environments/environment-context';
import { useApps } from './useApps';
import { useLatestUnattachedSync } from './useUnattachedSyncs';
import { useAuth, useOrganization } from '@clerk/tanstack-react-start';

type Props = {
  isArchived?: boolean;
  previewComputeCard?: boolean;
  // Supply only a complete, account-wide result from the backend.
  computeInventory?: { accountID: string; hasComputeHostedApps: boolean };
};

export function Apps({
  isArchived = false,
  previewComputeCard = false,
  computeInventory,
}: Props) {
  const env = useEnvironment();
  const { userId, orgId } = useAuth();
  const unattachedSyncRes = useLatestUnattachedSync({
    envID: env.id,
    userId,
  });
  if (unattachedSyncRes.error) {
    // Swallow error because we don't want to crash the page.
    console.error(unattachedSyncRes.error);
  }

  const appsRes = useApps({ envID: env.id, isArchived, userId });
  const { organization } = useOrganization();
  const accountID = organization?.publicMetadata.accountID;
  const externalAppsOnly =
    computeInventory?.hasComputeHostedApps === false &&
    computeInventory.accountID === accountID;
  const access = useComputeAccess(
    externalAppsOnly && !isArchived && !!appsRes.data?.length,
    accountID,
  );
  if (appsRes.error) {
    throw appsRes.error;
  }

  if (appsRes.isPending) {
    return (
      <div className="mb-4 flex items-center justify-center">
        <div className="w-full">
          <SkeletonCard />
        </div>
      </div>
    );
  }

  const apps = appsRes.data;
  const hasApps = apps.length > 0;

  return (
    <div className="flex items-center justify-center">
      <div className="w-full">
        {!hasApps && !unattachedSyncRes.data && !isArchived && (
          <>
            <EmptyActiveCard envSlug={env.slug} />
            <AppFAQ />
          </>
        )}
        {!hasApps && isArchived && <EmptyArchivedCard />}
        {(previewComputeCard || access) &&
          hasApps &&
          !isArchived &&
          userId &&
          orgId && (
            <ComputeHostingCard
              key={`${orgId}:${userId}:${previewComputeCard}`}
              envSlug={env.slug}
              tracking={previewComputeCard ? undefined : access ?? undefined}
              dismissalKey={`compute-card${
                previewComputeCard ? '-preview' : ''
              }:${orgId}:${userId}`}
            />
          )}
        {hasApps && <AppCards apps={apps} envSlug={env.slug} />}
        {unattachedSyncRes.data && !isArchived && (
          <>
            <UnattachedSyncsCard
              envSlug={env.slug}
              latestSyncTime={unattachedSyncRes.data}
            />
            {!hasApps && <AppFAQ />}
          </>
        )}
      </div>
    </div>
  );
}
