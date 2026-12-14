import { createFileRoute, Outlet } from '@tanstack/react-router';

import { InsightsGuard } from '@/components/InsightsGuard';

// Guards every /sessions route (keys, a key's sessions, a session's runs):
// they all query resolvers that need --duckdb or --clickhouse.
export const Route = createFileRoute('/_dashboard/sessions')({
  component: SessionsLayout,
});

function SessionsLayout() {
  return (
    <InsightsGuard>
      <Outlet />
    </InsightsGuard>
  );
}
