import { createFileRoute, notFound } from '@tanstack/react-router';
import { computePreview } from '@/components/Compute/preview';
import { ComputeDashboard } from '@/components/Compute/ComputeDashboard';

export const Route = createFileRoute('/_authed/env/$envSlug/compute/')({
  beforeLoad: () => {
    if (!computePreview) throw notFound();
  },
  component: ComputeDashboard,
});
