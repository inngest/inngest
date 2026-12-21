import { createFileRoute, Outlet } from '@tanstack/react-router';

import { InsightsGuard } from '@/components/InsightsGuard';

// Agent stats are read with Insights SQL, which needs --duckdb or --clickhouse.
export const Route = createFileRoute('/_dashboard/agents')({
  component: AgentsLayout,
});

function AgentsLayout() {
  return (
    <InsightsGuard>
      <Outlet />
    </InsightsGuard>
  );
}
