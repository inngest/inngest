import { createFileRoute, notFound } from '@tanstack/react-router';
import { ComputeOverview } from '@/components/Compute/ComputeOverview';
import { ComputeBranchEmptyState } from '@/components/Compute/ComputeBranchEmptyState';
import { useComputeOverviewAccess } from '@/components/Compute/useComputeOverviewAccess';
import { useEnvironment } from '@/components/Environments/environment-context';
import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';
import { computePreview } from '@/components/Compute/preview';
import { ComputeDashboard } from '@/components/Compute/ComputeDashboard';

export const Route = createFileRoute('/_authed/env/$envSlug/compute/')({
  component: ComputePage,
  ssr: false,
});

function ComputePage() {
  const { envSlug } = Route.useParams();
  const env = useEnvironment();
  const apiFetch = useInngestAPIFetch(env.slug);
  const { compute, branch, isPending } = useComputeOverviewAccess(env);
  if (isPending) return null;
  // the deployments and logs dashboard is in preview, where any account can
  // open it; production keeps the overview and its access check until it
  // ships.
  if (!compute && !computePreview) throw notFound();
  if (branch) return <ComputeBranchEmptyState />;
  if (computePreview || !compute) {
    return (
      <ComputeDashboard
        key={env.id}
        logSource={{ environmentID: env.id, apiFetch }}
        environment={env}
      />
    );
  }
  return (
    <ComputeOverview
      key={compute.accountID}
      envSlug={envSlug}
      tracking={compute}
    />
  );
}
