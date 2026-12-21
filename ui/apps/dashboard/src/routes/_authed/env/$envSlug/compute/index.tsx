import { createFileRoute, notFound } from '@tanstack/react-router';
import { ComputeOverview } from '@/components/Compute/ComputeOverview';
import { useComputeOverviewAccess } from '@/components/Compute/useComputeOverviewAccess';
import { useEnvironment } from '@/components/Environments/environment-context';

export const Route = createFileRoute('/_authed/env/$envSlug/compute/')({
  component: ComputePage,
  ssr: false,
});

function ComputePage() {
  const { envSlug } = Route.useParams();
  const { compute, isPending } = useComputeOverviewAccess(useEnvironment());
  if (isPending) return null;
  if (!compute) throw notFound();
  return (
    <ComputeOverview
      key={compute.accountID}
      envSlug={envSlug}
      tracking={compute}
    />
  );
}
