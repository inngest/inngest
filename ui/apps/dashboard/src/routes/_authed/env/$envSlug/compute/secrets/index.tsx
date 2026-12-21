import { createFileRoute, notFound } from '@tanstack/react-router';
import { ComputeSecrets } from '@/components/Compute/ComputeSecrets';
import { useComputeOverviewAccess } from '@/components/Compute/useComputeOverviewAccess';
import { useEnvironment } from '@/components/Environments/environment-context';

export const Route = createFileRoute('/_authed/env/$envSlug/compute/secrets/')({
  component: ComputeSecretsPage,
  ssr: false,
});

function ComputeSecretsPage() {
  const { envSlug } = Route.useParams();
  const { compute, isPending } = useComputeOverviewAccess(useEnvironment());
  if (isPending) return null;
  if (!compute) throw notFound();
  return <ComputeSecrets envSlug={envSlug} />;
}
