import { createFileRoute } from '@tanstack/react-router';

import { InsightsGuard } from '@/components/InsightsGuard';
import InsightsPage from '@/components/Insights/InsightsPage';

export const Route = createFileRoute('/_dashboard/insights/')({
  component: GuardedInsightsPage,
});

function GuardedInsightsPage() {
  return (
    <InsightsGuard>
      <InsightsPage />
    </InsightsGuard>
  );
}
