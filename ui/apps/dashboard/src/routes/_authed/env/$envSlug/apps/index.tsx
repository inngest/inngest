import { usePermissions } from '@/queries/usePermissions';

import { EmptyOnboardingCard } from '@/components/Apps/EmptyAppsCard';
import { SkeletonCard } from '@inngest/components/Apps/AppCard';
import { createFileRoute } from '@tanstack/react-router';

import AppFAQ from '@/components/Apps/AppFAQ';
import { Apps } from '@/components/Apps/Apps';
import { StatusMenu } from '@/components/Apps/StatusMenu';

import { useAppsEmptyState } from '@/components/Apps/useAppsEmptyState';
import { ComputeAppsEmptyState } from '@/components/Apps/ComputeAppsEmptyState';
import { pathCreator } from '@/utils/urls';
import { PermissionButton } from '@inngest/components/Button/PermissionButton';
import { Header } from '@inngest/components/Header/Header';
import { RiAddLine } from '@remixicon/react';
import { AppInfo } from './route';

export type AppsSearchParams = {
  archived?: string;
  preview?: 'compute' | 'compute-card';
};

export const Route = createFileRoute('/_authed/env/$envSlug/apps/')({
  component: AppsPage,
  validateSearch: (search: Record<string, unknown>): AppsSearchParams => {
    return {
      preview:
        import.meta.env.VITE_VERCEL_ENV === 'preview' &&
        (search.preview === 'compute' || search.preview === 'compute-card')
          ? search.preview
          : undefined,
      archived: search?.archived as string | undefined,
    };
  },
});

function AppsPage() {
  const { archived: archivedParam, preview } = Route.useSearch();
  const { envSlug } = Route.useParams();

  const can = usePermissions();
  const isArchived = archivedParam === 'true';
  const { isLoading, displayOnboarding, compute } = useAppsEmptyState(
    envSlug,
    isArchived,
  );

  const reviewingCompute =
    preview === 'compute' && displayOnboarding && !isArchived;

  return (
    <>
      <Header
        breadcrumb={[{ text: 'Apps' }]}
        infoIcon={<AppInfo />}
        action={
          (!isArchived || displayOnboarding) && (
            <PermissionButton
              allowed={can('apps:write:sync')}
              kind="primary"
              label="Sync new app"
              to={pathCreator.createApp({ envSlug })}
              icon={<RiAddLine />}
              iconSide="left"
            />
          )
        }
      />
      <div
        className={`bg-canvasBase mx-auto flex w-full max-w-4xl flex-1 flex-col px-6 pb-4 ${
          reviewingCompute || compute ? 'pt-12' : 'pt-16'
        }`}
      >
        {isLoading ? (
          <div className="mb-4 flex items-center justify-center">
            <div className="mt-[50px] w-full max-w-4xl">
              <SkeletonCard />
            </div>
          </div>
        ) : (
          <>
            {reviewingCompute || compute ? (
              <ComputeAppsEmptyState
                key={reviewingCompute ? 'preview' : compute?.accountID}
                envSlug={envSlug}
                preview={preview === 'compute' ? preview : undefined}
                tracking={reviewingCompute ? undefined : compute ?? undefined}
              />
            ) : displayOnboarding ? (
              <>
                <EmptyOnboardingCard />
                <AppFAQ />
              </>
            ) : (
              <>
                <div className="relative flex w-full flex-row justify-start">
                  <StatusMenu archived={isArchived} envSlug={envSlug} />
                </div>
                <Apps
                  isArchived={isArchived}
                  previewComputeCard={preview === 'compute-card'}
                />
              </>
            )}
          </>
        )}
      </div>
    </>
  );
}
