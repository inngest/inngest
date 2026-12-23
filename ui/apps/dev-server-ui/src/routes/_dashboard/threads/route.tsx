import { createFileRoute, Outlet } from '@tanstack/react-router';

import { InsightsGuard } from '@/components/InsightsGuard';

// Threads are read with Insights SQL, which needs --duckdb or --clickhouse.
export const Route = createFileRoute('/_dashboard/threads')({
  component: ThreadsLayout,
});

function ThreadsLayout() {
  return (
    <InsightsGuard>
      <Outlet />
    </InsightsGuard>
  );
}
