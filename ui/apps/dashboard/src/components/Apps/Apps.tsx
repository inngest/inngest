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
import { staticSlugs } from '@/utils/environments';
import { useEnvironment } from '@/components/Environments/environment-context';
import { useApps } from './useApps';
import { useLatestUnattachedSync } from './useUnattachedSyncs';
import { useAuth, useOrganization } from '@clerk/tanstack-react-start';

type Props = {
  isArchived?: boolean;
  previewComputeCard?: boolean;
};

export function Apps({
  isArchived = false,
  previewComputeCard = false,
}: Props) {
  const env = useEnvironment();
  const { userId } = useAuth();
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
  const eligibleList =
    env.slug === staticSlugs.production &&
    !isArchived &&
    !!appsRes.data?.length;
  const access = useComputeAccess(
    eligibleList && !previewComputeCard,
    accountID,
  );
  const dismissalKey = previewComputeCard
    ? `compute-card-preview:${accountID}`
    : `compute-card:${accountID}`;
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
        {eligibleList &&
          typeof accountID === 'string' &&
          (previewComputeCard || access) && (
            <ComputeHostingCard
              key={dismissalKey}
              envSlug={env.slug}
              tracking={access ?? undefined}
              dismissalKey={dismissalKey}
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
