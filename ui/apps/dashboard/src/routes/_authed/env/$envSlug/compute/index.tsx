import { createFileRoute, notFound } from '@tanstack/react-router';
import { useEnvironment } from '@/components/Environments/environment-context';
import { useInngestAPIFetch } from '@/queries/useInngestAPIFetch';
import { computePreview } from '@/components/Compute/preview';
import { ComputeDashboard } from '@/components/Compute/ComputeDashboard';

export const Route = createFileRoute('/_authed/env/$envSlug/compute/')({
  beforeLoad: () => {
    if (!computePreview) throw notFound();
  },
  component: ComputePage,
});

function ComputePage() {
  const env = useEnvironment();
  const apiFetch = useInngestAPIFetch(env.slug);
  return (
    <ComputeDashboard
      key={env.id}
      logSource={{ environmentID: env.id, apiFetch }}
    />
  );
}
