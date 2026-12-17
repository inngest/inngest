import { createFileRoute, notFound } from '@tanstack/react-router';
import { computePreview } from '@/components/Compute/preview';
import { ComputeDashboard } from '@/components/Compute/ComputeDashboard';

export const Route = createFileRoute('/_authed/env/$envSlug/compute/')({
  beforeLoad: () => {
    if (!computePreview) throw notFound();
  },
  component: ComputePage,
});
function ComputePage() {
  const { envSlug } = Route.useParams();
  const navigate = Route.useNavigate();
  return (
    <ComputeDashboard
      openApp={(externalID) =>
        void navigate({
          to: '/env/$envSlug/apps/$externalID',
          params: { envSlug, externalID },
          search: { computeDemo: true },
        })
      }
    />
  );
}
