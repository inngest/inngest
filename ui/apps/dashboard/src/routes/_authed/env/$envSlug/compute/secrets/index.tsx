import { createFileRoute, notFound } from '@tanstack/react-router';
import { ComputeSecrets } from '@/components/Compute/ComputeSecrets';
import { ComputeBranchEmptyState } from '@/components/Compute/ComputeBranchEmptyState';
import { useComputeOverviewAccess } from '@/components/Compute/useComputeOverviewAccess';
import { useEnvironment } from '@/components/Environments/environment-context';
import { computePreview } from '@/components/Compute/preview';

export const Route = createFileRoute('/_authed/env/$envSlug/compute/secrets/')({
  component: ComputeSecretsPage,
  ssr: false,
});

function ComputeSecretsPage() {
  const { envSlug } = Route.useParams();
  const { compute, branch, isPending } =
    useComputeOverviewAccess(useEnvironment());
  if (isPending) return null;
  if (!compute && !computePreview) throw notFound();
  if (branch) return <ComputeBranchEmptyState />;
  return <ComputeSecrets envSlug={envSlug} />;
}
